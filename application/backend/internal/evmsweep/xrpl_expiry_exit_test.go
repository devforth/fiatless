package evmsweep

import (
	"context"
	"errors"
	"testing"

	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
)

// Once the scanner passes LastLedgerSequence without the hash, the exit releases the hold.
func TestAnXRPLRefusedSendIsReleasedByTheExpiryExit(t *testing.T) {
	t.Parallel()
	fixture := newXRPLSweepFixture(t)
	ctx := context.Background()
	networks := []uuid.UUID{fixture.blockchainID}

	fixture.broadcaster.outcome = xrploutbound.SendRejected
	fixture.broadcaster.echoOwnHash = false
	fixture.broadcaster.reported = ""
	fixture.enrol(t)
	if err := fixture.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	if err := fixture.worker.ProcessNext(ctx); !errors.Is(err, ErrInitialBroadcastAmbiguous) {
		t.Fatalf("a refused XRPL submit = %v, want %v", err, ErrInitialBroadcastAmbiguous)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND status = 'reconciliation_required'
	`, fixture.blockchainID); got != 1 {
		t.Fatalf("refused submit left %d executions in reconciliation_required, want 1", got)
	}
	if _, err := fixture.store.CompleteFinishedSessions(ctx, networks); err != nil {
		t.Fatalf("complete finished sessions: %v", err)
	}
	horizon := fixture.scalar(t, `
		SELECT last_ledger_sequence FROM xrpl_sweep_transaction_intents WHERE blockchain_id = ?
	`, fixture.blockchainID)
	if horizon <= 0 {
		t.Fatalf("read the last ledger: %d", horizon)
	}
	executionID := fixture.text(t, `
		SELECT id::text FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND status = 'reconciliation_required'
	`, fixture.blockchainID)

	// The scanner stands AT the last ledger: nothing may end the leg yet.
	fixture.advanceChain(t, horizon-1)
	if err := fixture.worker.TerminaliseExpired(ctx); err != nil {
		t.Fatalf("the exit before the last ledger: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations WHERE blockchain_id = ? AND status = 'active'
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the exit released the hold before the last ledger had passed")
	}
	requireSweepRefusal(t, fixture.db.Exec(`
		UPDATE evm_sweep_leg_executions SET status = 'expired_unsent', updated_at = clock_timestamp() WHERE id = ?
	`, executionID).Error, "55000", "ledger")

	// The last ledger is read, but the scanner may still rewind it and read the bytes in it.
	closed := horizon + int64(xrplruntime.MaxReorgDepth)
	fixture.advanceChain(t, closed-1)
	if err := fixture.worker.TerminaliseExpired(ctx); err != nil {
		t.Fatalf("the exit at the last ledger: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_fee_reservations AS reservation ON reservation.id = execution.fee_reservation_id
		 WHERE execution.id = ? AND execution.status = 'reconciliation_required' AND reservation.status = 'active'
	`, executionID); got != 1 {
		t.Fatal("the exit moved the leg while the last ledger could still be rewound")
	}
	requireSweepRefusal(t, fixture.db.Exec(`
		UPDATE evm_sweep_leg_executions SET status = 'expired_unsent', updated_at = clock_timestamp() WHERE id = ?
	`, executionID).Error, "55000", "ledger")

	fixture.advanceChain(t, closed)

	if err := fixture.worker.TerminaliseExpired(ctx); err != nil {
		t.Fatalf("terminalise the refused XRPL consolidation: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'released' AND release_reason_code = 'expired_without_inclusion'
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the fee hold was not released; the account is never swept again")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE blockchain_id = ? AND status = 'skipped' AND skip_reason_code = 'expired_unsent'
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the item did not leave the lane skipped")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND status = 'expired_unsent'
	`, fixture.blockchainID); got != 1 {
		t.Fatal("the execution is not terminal")
	}
}
