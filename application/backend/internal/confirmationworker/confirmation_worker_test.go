package confirmationworker_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical/canonicaltest"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const confirmationTestStream = "live:evm:canonical:v1"

func seedConfirmationCheckpoint(t *testing.T, network canonicaltest.Network, next, observed int64) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	lag := observed - (next - 1)
	id := uuid.New()
	if err := network.DB.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: id, BlockchainID: network.BlockchainID, Stream: confirmationTestStream,
		NextPosition: next, LastBlockID: &network.BlockID, LastBlockHash: &network.BlockHash,
		AllowlistRevision: 1, Version: 1,
		ObservedPosition: &observed, ObservedHash: new("0x" + strings.Repeat("ef", 32)),
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed confirmation checkpoint: %v", err)
	}
	return id
}

func advanceConfirmationCheckpoint(t *testing.T, db *gorm.DB, id uuid.UUID, next, observed int64) {
	t.Helper()
	lag := observed - (next - 1)
	if err := db.Exec(`
		UPDATE chain_sync_checkpoints
		SET next_position = ?, observed_position = ?,
		    observed_hash = ?, node_heads_observed_at = clock_timestamp(),
		    last_successful_scan_at = clock_timestamp(),
		    scanner_stale = false, scanner_lag = ?, version = version + 1,
		    updated_at = clock_timestamp()
		WHERE id = ?
	`, next, observed, "0x"+strings.Repeat("ef", 32), lag, id).Error; err != nil {
		t.Fatalf("advance confirmation checkpoint: %v", err)
	}
}

func TestConfirmationWorkerCountProgressSettlementAndReorgReversal(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := canonicaltest.NewNetwork(t, db, "confirmation-count")
	controlled := "0x" + strings.Repeat("aa", 20)
	uncontrolled := "0x" + strings.Repeat("bb", 20)
	network.SeedWallet(t, controlled, true)
	checkpointID := seedConfirmationCheckpoint(t, network, 105, 110)

	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(network.BlockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	batch := network.TransferBatch(t, "78", 1, uncontrolled, controlled, "2000000000000000000")
	// Settlement must keep real chain time even for a transaction over ten years old.
	oldEventTime := time.Date(2015, 8, 7, 0, 0, 0, 0, time.UTC)
	batch.Transactions[0].Events[0].EventTime = &oldEventTime
	if _, err := writer.Write(context.Background(), batch); err != nil {
		t.Fatalf("write transaction awaiting confirmations: %v", err)
	}

	processor, err := confirmationworker.NewProcessor(db, "confirmation-worker-test")
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(context.Background(), network.BlockchainID, confirmationTestStream); err != nil {
		t.Fatalf("calculate partial confirmations: %v", err)
	}
	var transaction models.ChainTransaction
	if err := db.First(&transaction, "blockchain_id = ? AND tx_hash = ?", network.BlockchainID, batch.Transactions[0].TxHash).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirming || transaction.CurrentConfirmationCount == nil ||
		*transaction.CurrentConfirmationCount != 5 || transaction.RemainingConfirmationCount == nil ||
		*transaction.RemainingConfirmationCount != 9 || transaction.ProgressPercent == nil || *transaction.ProgressPercent != 35 {
		t.Fatalf("partial confirmation snapshot = %#v", transaction)
	}
	var earlyPostings int64
	if err := db.Model(&models.LedgerPosting{}).Count(&earlyPostings).Error; err != nil {
		t.Fatal(err)
	}
	if earlyPostings != 0 {
		t.Fatalf("provisional effects changed confirmed balance: %d postings", earlyPostings)
	}
	var early models.ChainEvent
	if err := db.First(&early, "chain_transaction_id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if early.Finality != models.ChainFinalityProvisional {
		t.Fatalf("the event of a transaction still confirming is %s, want provisional", early.Finality)
	}
	confirmationworker.MustExec(t, db, `UPDATE chain_sync_checkpoints SET scanner_stale = true WHERE id = ?`, checkpointID)
	if err := processor.ProcessNext(context.Background(), network.BlockchainID, confirmationTestStream); err != nil {
		t.Fatalf("a pending payment is not told that its scanner became stale: %v", err)
	}
	// A history walk stored it in another fork's block of that height too.
	fork := uuid.Max
	confirmationworker.MustExec(t, db, `
		INSERT INTO chain_events
		SELECT (jsonb_populate_record(event, jsonb_build_object('id', ?::uuid, 'event_key', event_key || ':fork',
		        'status', 'observed', 'source', 'indexer', 'block_id', NULL, 'block_hash', '0x' || repeat('fe', 32)))).*
		  FROM chain_events AS event WHERE id = ?`, fork, early.ID)

	advanceConfirmationCheckpoint(t, db, checkpointID, 114, 114)
	if err := processor.ProcessNext(context.Background(), network.BlockchainID, confirmationTestStream); err != nil {
		t.Fatalf("confirm transaction: %v", err)
	}
	if err := db.First(&transaction, "id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed || transaction.CurrentConfirmationCount == nil ||
		*transaction.CurrentConfirmationCount != 14 || transaction.RemainingConfirmationCount == nil ||
		*transaction.RemainingConfirmationCount != 0 || transaction.ProgressPercent == nil || *transaction.ProgressPercent != 100 ||
		transaction.ConfirmedAt == nil {
		t.Fatalf("confirmed snapshot = %#v", transaction)
	}
	var event models.ChainEvent
	if err := db.First(&event, "chain_transaction_id = ?", transaction.ID).Error; err != nil {
		t.Fatal(err)
	}
	if event.Status != models.ChainEventStatusCanonical || event.Finality != models.ChainFinalityConfirmed {
		t.Fatalf("confirmed event finality = %s/%s", event.Status, event.Finality)
	}
	var forked models.ChainEvent
	if err := db.First(&forked, "id = ?", fork).Error; err != nil || forked.Status != models.ChainEventStatusObserved {
		t.Fatalf("the payment's event in another fork's block is %s after its confirmation (%v), want observed: promoted, "+
			"it credits the payment twice", forked.Status, err)
	}
	var postings []models.LedgerPosting
	if err := db.Order("created_at, id").Find(&postings).Error; err != nil {
		t.Fatal(err)
	}
	if len(postings) != 1 || postings[0].Direction != models.LedgerPostingDirectionCredit ||
		postings[0].Amount.String() != "2" || !postings[0].EffectiveAt.Equal(oldEventTime) {
		t.Fatalf("confirmed exact postings = %#v", postings)
	}
	if err := processor.ProcessNext(context.Background(), network.BlockchainID, confirmationTestStream); !errors.Is(err, confirmationworker.ErrNoTransaction) {
		t.Fatalf("idle confirmation worker error = %v", err)
	}

	reorgTime := time.Now().UTC().Truncate(time.Microsecond)
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&models.ChainEvent{}).Where("chain_transaction_id = ?", transaction.ID).
			Updates(map[string]any{"status": models.ChainEventStatusOrphaned, "finality": models.ChainFinalityProvisional, "updated_at": reorgTime}).Error; err != nil {
			return err
		}
		if err := tx.Model(&models.ChainTransaction{}).Where("id = ?", transaction.ID).Updates(map[string]any{
			"state":              models.ChainTransactionStateReverted,
			"inclusion_block_id": nil, "inclusion_position": nil, "inclusion_block_hash": nil,
			"current_confirmation_count": int64(0), "remaining_confirmation_count": int64(14),
			"progress_percent": int16(0), "required_position": nil,
			"reverted_at": reorgTime, "updated_at": reorgTime,
		}).Error; err != nil {
			return err
		}
		return processor.ReverseReorgTx(context.Background(), tx, transaction.ID, reorgTime)
	}); err != nil {
		t.Fatalf("atomically reverse reorg: %v", err)
	}
	postings = nil
	if err := db.Order("created_at, id").Find(&postings).Error; err != nil {
		t.Fatal(err)
	}
	if len(postings) != 2 || postings[1].SourceType != models.LedgerPostingSourceReversal ||
		postings[1].Direction != models.LedgerPostingDirectionDebit || postings[1].Amount.String() != "2" ||
		!postings[1].EffectiveAt.Equal(reorgTime) ||
		postings[1].ReversesPostingID == nil || *postings[1].ReversesPostingID != postings[0].ID {
		t.Fatalf("reorg reversal postings = %#v", postings)
	}
	var balance string
	if err := db.Raw(`
		SELECT COALESCE(SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0)::text
		FROM ledger_postings WHERE chain_asset_id = ?
	`, network.AssetID).Scan(&balance).Error; err != nil {
		t.Fatal(err)
	}
	if balance != "0" {
		t.Fatalf("balance after reorg = %s, want 0", balance)
	}
	var audits int64
	if err := db.Model(&models.AuditEvent{}).Where("action = ?", "ledger.chain_effects.reversed").Count(&audits).Error; err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("reorg audit count = %d, want 1", audits)
	}
	var statusEvents int64
	if err := db.Model(&models.OutboxEvent{}).Where("aggregate_id = ?", transaction.ID.String()).Count(&statusEvents).Error; err != nil {
		t.Fatal(err)
	}
	if statusEvents != 2 {
		t.Fatalf("confirmed/reverted outbox count = %d, want 2", statusEvents)
	}
}
