package repositories_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const sweepSettlementWorker = "sweep-settlement-worker"

// seedBroadcastSweep drives one native sweep leg to an accepted initial
// broadcast, leaving the execution and its nonce allocation in 'broadcast'.
func seedBroadcastSweep(
	t *testing.T,
) (preparedFixture, evmsweep.PreparedSweepAttempt) {
	t.Helper()
	fixture := newPreparedNativeFixture(t)
	prepared := prepareMigration27Attempt(t, fixture)
	if err := fixture.store.BroadcastInitial(
		t.Context(), prepared, 30*time.Second, time.Second,
		func(context.Context, []byte) (string, error) {
			return prepared.TxHash, nil
		},
	); err != nil {
		t.Fatalf("accept initial sweep broadcast: %v", err)
	}
	return fixture, prepared
}

// seedSweepCanonicalTransaction inserts the canonical transaction carrying the
// exact signed hash, plus its canonical confirmed event, the way ingestion
// would.
func seedSweepCanonicalTransaction(
	t *testing.T,
	fixture preparedFixture,
	txHash string,
	state string,
) uuid.UUID {
	t.Helper()
	transactionID := uuid.New()
	// required_confirmation_count must equal the fixture's active policy, which
	// requires exactly one confirmation.
	const required = int64(1)
	if err := fixture.db.Exec(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id,
			effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, required_position,
			confirmation_calculated_at, scanner_stale, metadata,
			created_at, updated_at
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?, 1, 'count', ?, 0, ?, 0, ?,
			now(), FALSE, '{}'::jsonb,
			now(), now()
		)
	`, transactionID, fixture.asset.BlockchainID, txHash,
		fixture.block.ID, fixture.block.Position, fixture.block.BlockHash,
		state, fixture.policyID, required, required,
		fixture.block.Position+required-1).Error; err != nil {
		t.Fatalf("seed canonical sweep transaction: %v", err)
	}
	if err := fixture.db.Exec(`
		INSERT INTO chain_events (
			id, blockchain_id, chain_transaction_id, block_id, block_position,
			block_hash, event_key, tx_id, event_kind, source, status, finality,
			allowlist_revision, event_time, metadata, created_at, updated_at
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?, 'evm_native_transfer', 'node',
			'canonical', 'confirmed', 1, now(), '{}'::jsonb,
			now(), now()
		)
	`, uuid.New(), fixture.asset.BlockchainID, transactionID,
		fixture.block.ID, fixture.block.Position, fixture.block.BlockHash,
		"evm:"+txHash+":native:root", txHash).Error; err != nil {
		t.Fatalf("seed canonical sweep event: %v", err)
	}
	return transactionID
}

func confirmSweepCanonicalTransaction(
	t *testing.T,
	fixture preparedFixture,
	transactionID uuid.UUID,
	sender string,
	fee string,
) {
	t.Helper()
	if err := fixture.db.Exec(`
		UPDATE chain_transactions
		   SET state = 'confirmed', succeeded = TRUE,
		       current_confirmation_count = required_confirmation_count,
		       remaining_confirmation_count = 0, progress_percent = 100,
		       fee = ?::numeric, raw_fee = ?, sender_address = ?,
		       confirmed_at = now(), updated_at = now()
		 WHERE id = ?
	`, fee, fee, sender, transactionID).Error; err != nil {
		t.Fatalf("confirm canonical sweep transaction: %v", err)
	}
}

func settleSweepOnce(
	t *testing.T,
	fixture preparedFixture,
) (evmsweep.SweepSettlementResult, error) {
	t.Helper()
	return fixture.store.SettleNextCanonicalSweep(
		t.Context(), sweepSettlementWorker,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
}

func sweepScalar(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	return count
}

// TestEVMSweepSettlementLinksBeforeConfirmation proves settlement grants
// project visibility and writes durable link provenance while the transaction
// is still confirming, without touching any money.
func TestEVMSweepSettlementLinksBeforeConfirmation(t *testing.T) {
	fixture, prepared := seedBroadcastSweep(t)
	transactionID := seedSweepCanonicalTransaction(
		t, fixture, prepared.TxHash, "detected",
	)

	result, err := settleSweepOnce(t, fixture)
	if err != nil {
		t.Fatalf("link confirming sweep transaction: %v", err)
	}
	if !result.Linked || result.Settled ||
		result.ChainTransactionID != transactionID {
		t.Fatalf("settlement result = %+v, want linked and unsettled", result)
	}

	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_transaction_links
		 WHERE evm_sweep_leg_execution_id = ? AND chain_transaction_id = ?
		   AND tx_hash = ?
	`, prepared.ExecutionID, transactionID, prepared.TxHash); got != 1 {
		t.Fatalf("settlement links = %d, want 1", got)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM project_chain_transaction_roles
		 WHERE chain_transaction_id = ? AND role = 'sweep'
	`, transactionID); got != 1 {
		t.Fatalf("sweep transaction roles = %d, want 1", got)
	}

	// No money moved: the hold is untouched and the leg is still broadcast.
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE id = ? AND status = 'active' AND settlement_posting_id IS NULL
	`, fixture.reservation.ID); got != 1 {
		t.Fatal("linking a confirming transaction must not consume the fee hold")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE id = ? AND status = 'broadcast'
	`, prepared.ExecutionID); got != 1 {
		t.Fatal("linking must not settle the execution")
	}

	// Replay is idempotent: the same link, never a second one.
	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("replay settlement link: %v", err)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_transaction_links
		 WHERE evm_sweep_leg_execution_id = ?
	`, prepared.ExecutionID); got != 1 {
		t.Fatalf("replayed settlement wrote %d links, want 1", got)
	}
}

// TestEVMSweepSettlementWaitsForCanonicalFeePosting proves the money-safety
// property: a confirmed transaction alone never consumes the hold. Settlement
// waits for canonical ingestion to write the exact native-fee posting, so the
// hold can only ever be consumed against real posted evidence.
func TestEVMSweepSettlementWaitsForCanonicalFeePosting(t *testing.T) {
	fixture, prepared := seedBroadcastSweep(t)
	transactionID := seedSweepCanonicalTransaction(
		t, fixture, prepared.TxHash, "detected",
	)
	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("link sweep transaction: %v", err)
	}

	source := strings.ToLower(*fixture.wallet.Address)
	confirmSweepCanonicalTransaction(t, fixture, transactionID, source, "21000")

	result, err := settleSweepOnce(t, fixture)
	if err != nil {
		t.Fatalf("settle confirmed sweep without a fee posting: %v", err)
	}
	if result.Settled {
		t.Fatal("settlement consumed the hold before canonical ingestion posted the fee")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE id = ? AND status = 'active'
	`, fixture.reservation.ID); got != 1 {
		t.Fatal("fee hold must stay active until its exact posting exists")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_nonce_allocations
		 WHERE evm_sweep_leg_execution_id = ? AND status = 'broadcast'
	`, prepared.ExecutionID); got != 1 {
		t.Fatal("nonce allocation must not be confirmed before settlement")
	}
}

// TestEVMSweepSettlementRejectsForeignSender proves a confirmed transaction
// whose sender is not the exact signed source never settles.
func TestEVMSweepSettlementRejectsForeignSender(t *testing.T) {
	fixture, prepared := seedBroadcastSweep(t)
	transactionID := seedSweepCanonicalTransaction(
		t, fixture, prepared.TxHash, "detected",
	)
	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("link sweep transaction: %v", err)
	}
	confirmSweepCanonicalTransaction(
		t, fixture, transactionID,
		"0x"+strings.Repeat("c", 40), "21000",
	)

	_, err := settleSweepOnce(t, fixture)
	if !errors.Is(err, evmsweep.ErrSweepSettlementConflict) {
		t.Fatalf("foreign sender settlement error = %v, want conflict", err)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE id = ? AND status = 'active'
	`, fixture.reservation.ID); got != 1 {
		t.Fatal("a contradicted sender must leave the hold untouched")
	}
}

// TestEVMSweepSettlementIgnoresUnwiredNetworks proves a worker only settles the
// runtime networks composed into it.
func TestEVMSweepSettlementIgnoresUnwiredNetworks(t *testing.T) {
	fixture, prepared := seedBroadcastSweep(t)
	seedSweepCanonicalTransaction(t, fixture, prepared.TxHash, "detected")

	_, err := fixture.store.SettleNextCanonicalSweep(
		t.Context(), sweepSettlementWorker, []uuid.UUID{uuid.New()},
	)
	if !errors.Is(err, evmsweep.ErrNoSweepSettlement) {
		t.Fatalf("unwired settlement error = %v, want no work", err)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_transaction_links
	`); got != 0 {
		t.Fatal("an unwired worker must not link another runtime's sweep")
	}
}
