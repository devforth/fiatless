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

// Every transition is production's; the test supplies only what a node would report.
func TestOutboundReorgResolvesAReappearanceInsideTheRealCanonicalPath(t *testing.T) {
	for _, lane := range reorgLanes {
		for _, attempt := range reorgAttempts {
			t.Run(lane.name+"/"+attempt.name, func(t *testing.T) {
				orphan := lane.seed(t, attempt.resign)
				rewindThroughTheCanonicalScanner(t, orphan)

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

// Rebuilt from the lane's rows, so the writer recognises each event rather than creating a second.
func reappearThroughTheCanonicalWriter(t *testing.T, orphan laneOrphan) {
	t.Helper()

	var row struct {
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
		TxHash       string    `gorm:"column:tx_hash"`
		Sender       *string   `gorm:"column:sender_address"`
		Recipient    *string   `gorm:"column:recipient_address"`
		Fee          *string   `gorm:"column:fee"`
		RawFee       *string   `gorm:"column:raw_fee"`
		Succeeded    *bool     `gorm:"column:succeeded"`
		Position     int64     `gorm:"column:inclusion_position"`
	}
	if err := orphan.db.Raw(`
		SELECT blockchain_id, tx_hash, sender_address, recipient_address, fee::text AS fee, raw_fee,
		       succeeded, inclusion_position
		  FROM chain_transactions WHERE id = ?
	`, orphan.transactionID).Scan(&row).Error; err != nil {
		t.Fatalf("read the orphaned transaction's identity: %v", err)
	}
	var eventRows []struct {
		AllowlistRev int64      `gorm:"column:allowlist_revision"`
		EventKey     string     `gorm:"column:event_key"`
		TxID         string     `gorm:"column:tx_id"`
		EventKind    string     `gorm:"column:event_kind"`
		EventTime    *time.Time `gorm:"column:event_time"`
	}
	if err := orphan.db.Raw(`
		SELECT allowlist_revision, event_key, tx_id, event_kind, event_time
		  FROM chain_events WHERE chain_transaction_id = ?
		 ORDER BY created_at, event_key
	`, orphan.transactionID).Scan(&eventRows).Error; err != nil {
		t.Fatalf("read the orphaned transaction's events: %v", err)
	}
	if row.TxHash == "" || len(eventRows) == 0 {
		t.Fatalf("the orphaned transaction has no event to reappear with: %+v", row)
	}

	events := make([]canonical.Event, 0, len(eventRows))
	for _, event := range eventRows {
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
		`, orphan.transactionID, event.EventKey).Scan(&effectRows).Error; err != nil {
			t.Fatalf("read the orphaned transaction's effects: %v", err)
		}
		effects := make([]canonical.Effect, 0, len(effectRows))
		for _, effect := range effectRows {
			// Read amount and raw_amount from their own columns: the writer cross-checks them against decimals.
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
		events = append(events, canonical.Event{
			EventKey: event.EventKey, TxID: event.TxID, EventKind: event.EventKind,
			// A new observation key: reusing the old one would be replay provenance, not a reappearance.
			ObservationKey: "reappearance:" + event.EventKey,
			EventTime:      event.EventTime,
			Metadata:       json.RawMessage(`{}`),
			Effects:        effects,
		})
	}

	// Past every canonical block: uq_chain_blocks_canonical_position allows one per height.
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
	// fee and raw_fee both feed the envelope comparison, so parse each from its own column.
	var fee *ledger.ExactAmount
	if row.Fee != nil {
		parsed, parseErr := ledger.ParseExactAmount(*row.Fee)
		if parseErr != nil {
			t.Fatalf("parse the recorded fee %q: %v", *row.Fee, parseErr)
		}
		fee = &parsed
	}
	if _, err := writer.Write(t.Context(), canonical.Batch{
		BlockchainID: row.BlockchainID, AllowlistRevision: eventRows[0].AllowlistRev,
		Source: models.ChainEventSourceNode, Provider: "reappearance-node",
		Status:   models.ChainEventStatusObserved,
		Finality: models.ChainFinalityProvisional, ObservedAt: time.Now().UTC(),
		Transactions: []canonical.Transaction{{
			TxHash: row.TxHash,
			Block: canonical.BlockReference{
				ID: &blockID, Position: reappearedPosition, Hash: reappearedHash,
			},
			// Not persisted, so not readable; the resurrection does not touch it.
			TransactionIndex: 0,
			SenderAddress:    row.Sender, RecipientAddress: row.Recipient,
			Fee: fee, RawFee: row.RawFee, Succeeded: row.Succeeded,
			Metadata: json.RawMessage(`{}`),
			Events:   events,
		}},
	}); err != nil {
		t.Fatalf("write the reappearance batch: %v", err)
	}
}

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
