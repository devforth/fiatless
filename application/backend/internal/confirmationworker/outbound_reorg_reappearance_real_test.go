package confirmationworker

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
)

// TestOutboundReorgResolvesAReappearanceInsideTheRealCanonicalPath closes R2's
// last item: the reappearance half of the matrix, driven through production
// instead of through a test-owned transaction.
//
// # What the hand-written version could not prove
//
// resolveCanonicalReappearance writes chain_events back to 'canonical' and
// chain_transactions straight to state='confirmed' with its own SQL, then calls
// the unexported resolveOutboundCanonicalReorg. Setting 'confirmed' by hand skips
// the guard the production promotion actually passes through —
// processor.go:191 advances only rows in ('detected','confirming') — and skips
// materializeConfirmedEffects with it, which is the OTHER thing that fires on
// reaching 'confirmed'. So the hand-written version proved the resolution's
// arithmetic while stepping over the two things that must happen beside it.
//
// # What runs here instead
//
// Every state transition is production's:
//
//	scanner rewind      -> transaction 'reverted', events orphaned  (already proved
//	                       by TestOutboundReorgProjectsInsideTheRealScannerRewind)
//	canonical.Writer    -> resurrects it to 'detected' at new coordinates, clearing
//	                       reverted_at and resetting the confirmation counters
//	scanner, forward    -> the checkpoint advances over the new branch, which is
//	                       what makes confirmations accrue
//	Processor.ProcessNext -> promotes 'detected' -> 'confirmed' and fires
//	                       materializeConfirmedEffects and
//	                       resolveOutboundCanonicalReorg together, in one
//	                       transaction, exactly as production does
//
// The only thing this test supplies is what a NODE would say: the block the
// transaction reappeared in, and the batch reporting it. That batch is read back
// out of the database rather than invented, so it is byte-for-byte the identity
// the lane itself produced — a different event key would create a second event and
// the "exactly one event" assertion would catch it.
func TestOutboundReorgResolvesAReappearanceInsideTheRealCanonicalPath(t *testing.T) {
	for _, lane := range reorgLanes {
		for _, attempt := range reorgAttempts {
			t.Run(lane.name+"/"+attempt.name, func(t *testing.T) {
				orphan := lane.seed(t, attempt.resign)
				rewindThroughTheCanonicalScanner(t, orphan)

				// The reversal really happened before the reappearance is offered.
				// Without this the test could pass over a transaction that was never
				// orphaned, which is the one shape that proves nothing.
				if state := transactionState(t, orphan.db, orphan.transactionID); state !=
					string(models.ChainTransactionStateReverted) {
					t.Fatalf("the transaction is %q after the rewind, want reverted", state)
				}

				reappearThroughTheCanonicalWriter(t, orphan)
				if state := transactionState(t, orphan.db, orphan.transactionID); state !=
					string(models.ChainTransactionStateDetected) {
					t.Fatalf("the transaction is %q after the reappearance batch, want "+
						"detected: the writer did not resurrect it, so the promotion "+
						"below would be measuring nothing", state)
				}

				confirmThroughTheRealProcessor(t, orphan)

				assertCanonicalReappearance(
					t, orphan.db, orphan.withdrawalID,
					len(strings.Split(lane.shape.settlementRoles, ",")))
			})
		}
	}
}

// reappearThroughTheCanonicalWriter reports the orphaned transaction again, at a
// new block on the branch the node now serves, through the production canonical
// writer.
//
// The batch is reconstructed from the rows the lane wrote: same tx hash, same
// event key, same effects. That matters twice. It is the identity a real node
// would report for the same transaction, and it is what makes the writer RECOGNISE
// the event instead of creating a second one — writer.go writes effects only when
// the event row is new, so a reconstructed batch adds nothing and the resurrection
// is the only change.
func reappearThroughTheCanonicalWriter(t *testing.T, orphan laneOrphan) {
	t.Helper()

	var row struct {
		BlockchainID uuid.UUID  `gorm:"column:blockchain_id"`
		TxHash       string     `gorm:"column:tx_hash"`
		Sender       *string    `gorm:"column:sender_address"`
		Recipient    *string    `gorm:"column:recipient_address"`
		Fee          *string    `gorm:"column:fee"`
		RawFee       *string    `gorm:"column:raw_fee"`
		Succeeded    *bool      `gorm:"column:succeeded"`
		Position     int64      `gorm:"column:inclusion_position"`
		AllowlistRev int64      `gorm:"column:allowlist_revision"`
		EventKey     string     `gorm:"column:event_key"`
		TxID         string     `gorm:"column:tx_id"`
		EventKind    string     `gorm:"column:event_kind"`
		EventTime    *time.Time `gorm:"column:event_time"`
	}
	if err := orphan.db.Raw(`
		SELECT transaction.blockchain_id, transaction.tx_hash,
		       transaction.sender_address,
		       transaction.recipient_address, transaction.fee::text AS fee,
		       transaction.raw_fee,
		       transaction.succeeded, transaction.inclusion_position,
		       event.allowlist_revision, event.event_key, event.tx_id,
		       event.event_kind, event.event_time
		  FROM chain_transactions transaction
		  JOIN chain_events event ON event.chain_transaction_id = transaction.id
		 WHERE transaction.id = ?
		 ORDER BY event.created_at
		 LIMIT 1
	`, orphan.transactionID).Scan(&row).Error; err != nil {
		t.Fatalf("read the orphaned transaction's identity: %v", err)
	}
	if row.TxHash == "" || row.EventKey == "" {
		t.Fatalf("the orphaned transaction has no event to reappear with: %+v", row)
	}

	var effectRows []struct {
		EffectKey    string          `gorm:"column:effect_key"`
		EffectIndex  int             `gorm:"column:effect_index"`
		ChainAssetID uuid.UUID       `gorm:"column:chain_asset_id"`
		Address      string          `gorm:"column:address"`
		Amount       string          `gorm:"column:amount"`
		RawAmount    string          `gorm:"column:raw_amount"`
		Kind         string          `gorm:"column:kind"`
		Metadata     json.RawMessage `gorm:"column:metadata"`
	}
	if err := orphan.db.Raw(`
		SELECT effect.effect_key, effect.effect_index, effect.chain_asset_id,
		       effect.address, effect.amount::text AS amount, effect.raw_amount,
		       effect.kind, effect.metadata
		  FROM chain_effects effect
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ? AND event.event_key = ?
		 ORDER BY effect.effect_index
	`, orphan.transactionID, row.EventKey).Scan(&effectRows).Error; err != nil {
		t.Fatalf("read the orphaned transaction's effects: %v", err)
	}
	// Zero effects is legitimate and is not a broken fixture: the XRPL lane records
	// its event with no canonical effects at all, while the Tron and Solana lanes
	// record several. Either way the event already exists, and the writer adds
	// effects only when it creates the event row, so what matters here is that the
	// batch carries the event's OWN effects — however many that is — rather than
	// inventing any.
	effects := make([]canonical.Effect, 0, len(effectRows))
	for _, effect := range effectRows {
		// `amount` is the decimal amount and `raw_amount` the atomic one. The
		// writer cross-checks them against the asset's decimals, so reading both
		// from their own columns is what makes the reconstructed batch valid —
		// parsing the atomic string into both fails with "exact amount differs
		// from raw atomic amount".
		amount, err := ledger.ParseExactAmount(effect.Amount)
		if err != nil {
			t.Fatalf("parse the recorded effect amount %q: %v", effect.Amount, err)
		}
		effects = append(effects, canonical.Effect{
			EffectKey: effect.EffectKey, EffectIndex: effect.EffectIndex,
			ChainAssetID: effect.ChainAssetID, Address: effect.Address,
			Amount: amount, RawAmount: effect.RawAmount,
			Kind: models.ChainEffectKind(effect.Kind), Metadata: effect.Metadata,
		})
	}

	// The block on the new branch, placed past every canonical block this network
	// already has. uq_chain_blocks_canonical_position admits one canonical block per
	// height, and the rewind left rows around the old inclusion — a reappearance
	// AHEAD of the head is also what a fork that kept building actually looks like.
	var head int64
	if err := orphan.db.Raw(`
		SELECT COALESCE(MAX(position), 0) FROM chain_blocks
		 WHERE blockchain_id = ? AND status = 'canonical'
	`, row.BlockchainID).Row().Scan(&head); err != nil {
		t.Fatalf("read the canonical head: %v", err)
	}
	if head < row.Position {
		head = row.Position
	}
	reappearedPosition := head + 1
	reappearedHash := "0x" + strings.Repeat("d1", 32)
	blockID := seedReappearanceBlock(
		t, orphan.db, row.BlockchainID, reappearedPosition, reappearedHash,
	)

	writer, err := canonical.NewWriter(orphan.db)
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	// `fee` is decimal and `raw_fee` atomic, the same split the effects have. The
	// envelope comparison checks BOTH (writer.go:721), so parsing the atomic value
	// into the exact one reads as a different transaction and the batch is refused
	// with transaction_envelope_mismatch.
	var fee *ledger.ExactAmount
	if row.Fee != nil {
		parsed, parseErr := ledger.ParseExactAmount(*row.Fee)
		if parseErr != nil {
			t.Fatalf("parse the recorded fee %q: %v", *row.Fee, parseErr)
		}
		fee = &parsed
	}
	if _, err := writer.Write(t.Context(), canonical.Batch{
		BlockchainID: row.BlockchainID, AllowlistRevision: row.AllowlistRev,
		Source: models.ChainEventSourceNode, Provider: "reappearance-node",
		Status:   models.ChainEventStatusObserved,
		Finality: models.ChainFinalityProvisional, ObservedAt: time.Now().UTC(),
		Transactions: []canonical.Transaction{{
			TxHash: row.TxHash,
			Block: canonical.BlockReference{
				ID: &blockID, Position: reappearedPosition, Hash: reappearedHash,
			},
			// chain_transactions does not persist the transaction index, so it
			// cannot be read back. It is provenance rather than monetary content
			// and the resurrection does not touch it.
			TransactionIndex: 0,
			SenderAddress:    row.Sender, RecipientAddress: row.Recipient,
			Fee: fee, RawFee: row.RawFee, Succeeded: row.Succeeded,
			Metadata: json.RawMessage(`{}`),
			Events: []canonical.Event{{
				EventKey: row.EventKey, TxID: row.TxID, EventKind: row.EventKind,
				// A new observation key: this is a genuinely new sighting, by a
				// node that is now on the other branch. Reusing the old one would
				// be replay provenance rather than a reappearance.
				ObservationKey: "reappearance:" + row.EventKey,
				EventTime:      row.EventTime,
				Metadata:       json.RawMessage(`{}`),
				Effects:        effects,
			}},
		}},
	}); err != nil {
		t.Fatalf("write the reappearance batch: %v", err)
	}
}

// seedReappearanceBlock records the block the node now serves at that height,
// canonical, because a NODE batch must cite an authoritative block row.
func seedReappearanceBlock(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, position int64, hash string,
) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if err := db.Exec(`
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, metadata, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional', '{}', now(), now())
	`, id, blockchainID, position, hash,
		"0x"+strings.Repeat("f0", 32)).Error; err != nil {
		t.Fatalf("seed the reappearance block: %v", err)
	}
	return id
}

// confirmThroughTheRealProcessor advances the checkpoint past the reappearance and
// lets Processor.ProcessNext promote the transaction the way production does.
//
// The checkpoint move is the transport half — it is what a scanner that kept
// importing the new branch would have written — and the promotion itself is
// entirely the processor's: it is what passes the ('detected','confirming') guard
// and what fires materializeConfirmedEffects and resolveOutboundCanonicalReorg in
// the same transaction.
func confirmThroughTheRealProcessor(t *testing.T, orphan laneOrphan) {
	t.Helper()

	var target struct {
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
		Position     int64     `gorm:"column:inclusion_position"`
		Required     *int64    `gorm:"column:required_confirmation_count"`
	}
	if err := orphan.db.Raw(`
		SELECT blockchain_id, inclusion_position, required_confirmation_count
		  FROM chain_transactions WHERE id = ?
	`, orphan.transactionID).Scan(&target).Error; err != nil {
		t.Fatalf("read the reappeared inclusion: %v", err)
	}
	required := int64(1)
	if target.Required != nil && *target.Required > 0 {
		required = *target.Required
	}
	head := target.Position + required + 1

	var stream string
	if err := orphan.db.Raw(`
		SELECT stream FROM chain_sync_checkpoints WHERE blockchain_id = ? LIMIT 1
	`, target.BlockchainID).Row().Scan(&stream); err != nil {
		t.Fatalf("read the lane's checkpoint stream: %v", err)
	}
	// Enough of the new branch imported for the reappearance to be buried by its
	// own required depth. Nothing about the transaction is touched here.
	if err := orphan.db.Exec(`
		UPDATE chain_sync_checkpoints
		   SET next_position = ?, observed_position = ?,
		       node_heads_observed_at = now(), last_successful_scan_at = now(),
		       scanner_stale = false, scanner_lag = 0, updated_at = now()
		 WHERE blockchain_id = ? AND stream = ?
	`, head+1, head, target.BlockchainID, stream).Error; err != nil {
		t.Fatalf("advance the checkpoint over the new branch: %v", err)
	}

	processor, err := NewProcessor(orphan.db, "reappearance-processor")
	if err != nil {
		t.Fatalf("compose the confirmation processor: %v", err)
	}
	for cycle := 0; cycle < 8; cycle++ {
		if err := processor.ProcessNext(t.Context(), target.BlockchainID, stream); err != nil {
			t.Fatalf("confirmation cycle %d: %v", cycle, err)
		}
		if transactionState(t, orphan.db, orphan.transactionID) ==
			string(models.ChainTransactionStateConfirmed) {
			return
		}
	}
	t.Fatalf("the reappeared transaction is %q after eight confirmation cycles, want "+
		"confirmed; the promotion never fired, so neither did the resolution",
		transactionState(t, orphan.db, orphan.transactionID))
}

func transactionState(t *testing.T, db *gorm.DB, transactionID uuid.UUID) string {
	t.Helper()
	var state string
	if err := db.Raw(
		`SELECT state FROM chain_transactions WHERE id = ?`, transactionID,
	).Row().Scan(&state); err != nil {
		t.Fatalf("read the transaction state: %v", err)
	}
	return state
}
