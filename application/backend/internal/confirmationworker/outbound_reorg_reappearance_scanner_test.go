package confirmationworker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
)

type reappearObservation struct{ decoded scan.DecodedTransaction }

type reappearDecoder struct{}

func (reappearDecoder) Decode(o reappearObservation) (scan.DecodedTransaction, error) {
	return o.decoded, nil
}

type reappearSource struct {
	forkedHash string
	forkFrom   uint64
	parentHash string
	head       uint64
	reappearAt uint64
	decoded    scan.DecodedTransaction
	blockTime  time.Time
}

func (s reappearSource) Heads(context.Context) (scan.Heads, error) {
	head := scan.Head{Position: s.head, Hash: s.hashAt(s.head)}
	return scan.Heads{
		Observed: head, Safe: &head, Finalized: &head, ObservedAt: s.blockTime,
	}, nil
}

func (s reappearSource) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	return scan.BlockHeader{
		Position: position, Hash: s.hashAt(position),
		ParentHash: s.hashAt(position - 1), BlockTime: s.blockTime,
	}, nil
}

func (s reappearSource) Block(
	_ context.Context, position uint64,
) (scan.BlockEnvelope[reappearObservation], error) {
	envelope := scan.BlockEnvelope[reappearObservation]{
		Position: position, Hash: s.hashAt(position),
		ParentHash: s.hashAt(position - 1), BlockTime: s.blockTime,
	}
	if position == s.reappearAt {
		decoded := s.decoded
		decoded.BlockNumber = position
		decoded.BlockHash = envelope.Hash
		envelope.Observations = []reappearObservation{{decoded: decoded}}
	}
	return envelope, nil
}

func (s reappearSource) hashAt(position uint64) string {
	if position >= s.forkFrom {
		return forkHashAt(s.forkedHash, position)
	}
	return s.parentHash
}

// Distinct per height: one repeated hash fails the scanner's parent-linkage check.
func forkHashAt(base string, position uint64) string {
	suffix := []byte(base)
	suffix[len(suffix)-1] = byte('a' + position%16)
	return string(suffix)
}

// Only the node is a fixture: the scanner rewinds and re-imports, and the processor resolves.
func TestTheScannerItselfCarriesAReappearanceBackToConfirmed(t *testing.T) {
	for _, lane := range reorgLanes {
		for _, attempt := range reorgAttempts {
			t.Run(lane.name+"/"+attempt.name, func(t *testing.T) {
				orphan := lane.seed(t, attempt.resign)

				// Captured before the rewind: orphaning clears the inclusion coordinates.
				decoded, blockchainID, orphanedAt := decodedTransactionFromDatabase(t, orphan)

				rewindThroughTheCanonicalScanner(t, orphan)

				assertTransactionReverted(t, orphan)

				reappearThroughTheCanonicalScanner(t, orphan, decoded, blockchainID, orphanedAt)
			})
		}
	}
}

func assertTransactionReverted(t *testing.T, orphan laneOrphan) {
	t.Helper()
	var state string
	if err := orphan.db.Raw(
		`SELECT state FROM chain_transactions WHERE id = ?`, orphan.transactionID,
	).Row().Scan(&state); err != nil {
		t.Fatalf("read the orphaned transaction state: %v", err)
	}
	if state != "reverted" {
		t.Fatalf("transaction state before the reappearance = %q, want reverted; "+
			"the rewind did not orphan it and the forward pass would be a first "+
			"arrival rather than a reappearance", state)
	}
}

func reappearThroughTheCanonicalScanner(
	t *testing.T, orphan laneOrphan,
	decoded scan.DecodedTransaction, blockchainID uuid.UUID, orphanedAt uint64,
) {
	t.Helper()

	writer, err := canonical.NewWriter(orphan.db)
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	processor, err := NewProcessor(orphan.db, "reappearance-scanner")
	if err != nil {
		t.Fatalf("compose the confirmation processor: %v", err)
	}

	const stream = "live:rewind:test:v1"
	reappearAt := orphanedAt + 1
	source := reappearSource{
		forkedHash: "0x" + strings.Repeat("f0", 32),
		forkFrom:   orphanedAt,
		parentHash: parentHashOf(t, orphan.db, blockchainID, orphanedAt-1),
		// Above the reappearance, so the scanner walks past it and accrues confirmations.
		head:       reappearAt + 3,
		reappearAt: reappearAt,
		decoded:    decoded,
		blockTime:  time.Now().UTC(),
	}
	scanner, err := scan.NewScanner[reappearObservation](
		orphan.db, scan.Envelopes[reappearObservation](source), reappearDecoder{}, writer, scan.Config{
			Stream: stream, BlockchainID: blockchainID,
			AllowlistRevision: latestAllowlistRevision(t, orphan.db, blockchainID), Owner: "reappearance-scanner",
			Provider: "reappearance-test", LeaseDuration: time.Minute,
			MaxReorgDepth: 8, ReorgProjector: processor,
		})
	if err != nil {
		t.Fatalf("compose the canonical scanner: %v", err)
	}

	for pass := 0; pass < 8; pass++ {
		if _, err := scanner.RunOnce(t.Context()); err != nil {
			t.Fatalf("scanner pass %d: %v", pass, err)
		}
	}

	var state string
	if err := orphan.db.Raw(
		`SELECT state FROM chain_transactions WHERE id = ?`, orphan.transactionID,
	).Row().Scan(&state); err != nil {
		t.Fatalf("read the transaction state after the forward scan: %v", err)
	}
	if state == "reverted" {
		t.Fatal("the scanner walked a fork containing the transaction and left it " +
			"reverted; a real reappearance would never be noticed and the " +
			"withdrawal would stay orphaned forever")
	}

	var rows int64
	if err := orphan.db.Raw(`
		SELECT count(*) FROM chain_transactions
		 WHERE blockchain_id = ? AND tx_hash = ?
	`, blockchainID, decoded.TxHash).Row().Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("the reappearance produced %d transaction rows for one hash; the "+
			"fork's copy was filed as a separate transaction", rows)
	}
}

func decodedTransactionFromDatabase(
	t *testing.T, orphan laneOrphan,
) (scan.DecodedTransaction, uuid.UUID, uint64) {
	t.Helper()
	var row struct {
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
		TxHash       string    `gorm:"column:tx_hash"`
		Sender       *string   `gorm:"column:sender_address"`
		Recipient    *string   `gorm:"column:recipient_address"`
		Fee          *string   `gorm:"column:fee"`
		RawFee       *string   `gorm:"column:raw_fee"`
		Succeeded    *bool     `gorm:"column:succeeded"`
		Position     uint64    `gorm:"column:inclusion_position"`
	}
	if err := orphan.db.Raw(`
		SELECT transaction.blockchain_id, transaction.tx_hash,
		       transaction.sender_address, transaction.recipient_address,
		       transaction.fee::text AS fee, transaction.raw_fee,
		       transaction.succeeded, transaction.inclusion_position
		  FROM chain_transactions transaction
		 WHERE transaction.id = ?
	`, orphan.transactionID).Scan(&row).Error; err != nil {
		t.Fatalf("read the orphaned transaction's identity: %v", err)
	}
	var eventRows []struct {
		ID        uuid.UUID `gorm:"column:id"`
		EventKey  string    `gorm:"column:event_key"`
		TxID      string    `gorm:"column:tx_id"`
		EventKind string    `gorm:"column:event_kind"`
	}
	// Every event: a re-decode yields the transfer and the fee alike.
	if err := orphan.db.Raw(`
		SELECT id, event_key, tx_id, event_kind FROM chain_events
		 WHERE chain_transaction_id = ? ORDER BY created_at, event_key
	`, orphan.transactionID).Scan(&eventRows).Error; err != nil {
		t.Fatalf("read the orphaned transaction's events: %v", err)
	}
	if row.TxHash == "" || len(eventRows) == 0 {
		t.Fatalf("the orphaned transaction has no event to reappear with: %+v", row)
	}

	events := make([]scan.Event, 0, len(eventRows))
	for _, event := range eventRows {
		var effectRows []struct {
			EffectKey    string    `gorm:"column:effect_key"`
			EffectIndex  int       `gorm:"column:effect_index"`
			ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
			Address      string    `gorm:"column:address"`
			Amount       string    `gorm:"column:amount"`
			RawAmount    string    `gorm:"column:raw_amount"`
			Kind         string    `gorm:"column:kind"`
		}
		if err := orphan.db.Raw(`
			SELECT effect_key, effect_index, chain_asset_id, address, amount::text AS amount, raw_amount, kind
			  FROM chain_effects WHERE event_id = ? ORDER BY effect_index
		`, event.ID).Scan(&effectRows).Error; err != nil {
			t.Fatalf("read the orphaned transaction's effects: %v", err)
		}
		effects := make([]scan.Effect, 0, len(effectRows))
		for _, effect := range effectRows {
			amount, err := ledger.ParseExactAmount(effect.Amount)
			if err != nil {
				t.Fatalf("parse effect amount %q: %v", effect.Amount, err)
			}
			effects = append(effects, scan.Effect{
				EffectKey: effect.EffectKey, EffectIndex: effect.EffectIndex,
				ChainAssetID: effect.ChainAssetID, Address: effect.Address,
				Amount: amount, RawAmount: effect.RawAmount,
				Kind: models.ChainEffectKind(effect.Kind),
			})
		}
		events = append(events, scan.Event{
			EventKey: event.EventKey, TxID: event.TxID, EventKind: event.EventKind, Effects: effects,
		})
	}

	var fee *ledger.ExactAmount
	if row.Fee != nil {
		parsed, err := ledger.ParseExactAmount(*row.Fee)
		if err != nil {
			t.Fatalf("parse the recorded fee %q: %v", *row.Fee, err)
		}
		fee = &parsed
	}
	succeeded := row.Succeeded != nil && *row.Succeeded

	return scan.DecodedTransaction{
		TxHash: row.TxHash, SenderAddress: derefOrEmpty(row.Sender),
		RecipientAddress: row.Recipient, Succeeded: succeeded,
		Fee: fee, RawFee: row.RawFee, Events: events,
	}, row.BlockchainID, row.Position
}

func derefOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func parentHashOf(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, position uint64,
) string {
	t.Helper()
	var hash string
	if err := db.Raw(`
		SELECT block_hash FROM chain_blocks
		 WHERE blockchain_id = ? AND position = ?
		 ORDER BY created_at DESC LIMIT 1
	`, blockchainID, position).Row().Scan(&hash); err != nil {
		t.Fatalf("read the ancestor hash at %d: %v", position, err)
	}
	return hash
}

// The revision the runtime decodes with: the latest it adopted.
func latestAllowlistRevision(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) int64 {
	t.Helper()
	var revision int64
	if err := db.Raw(`SELECT max(revision) FROM asset_allowlist_revisions WHERE blockchain_id = ?`,
		blockchainID).Row().Scan(&revision); err != nil {
		t.Fatalf("read the latest allowlist revision: %v", err)
	}
	return revision
}
