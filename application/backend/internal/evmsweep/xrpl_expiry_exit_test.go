package evmsweep

import (
	"context"
	"errors"
	"testing"

	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
)

// An XRPL consolidation whose submit rippled refused (a tec/tem code with no
// hash echoed back) is recorded ambiguous, because "already applied" is one of
// the refusal shapes, and until version 30 had no way out: the hold stayed
// active and the account was never swept again. The signed bytes carry
// LastLedgerSequence; once the scanner has committed every ledger past it
// without the hash, the bytes can never be applied and the exit releases the
// hold. protect_evm_sweep_leg_execution reads the sidecar's last_ledger_sequence
// against the XRPL checkpoint's next_position for the same proof, so a direct
// write cannot end the leg early either.
func TestAnXRPLRefusedSendIsReleasedByTheExpiryExit(t *testing.T) {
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

	// The scanner commits the ledger past the horizon without the hash.
	fixture.advanceChain(t, horizon)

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
