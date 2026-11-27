package evmsweep

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// A `rejected` attempt with no network send is a no-send proof, available at once unlike the expiry proof.

type releasedState struct {
	Execution string
	Item      string
	Hold      string
	Reason    string
}

func readReleasedState(t *testing.T, c *consolidationCore, executionID uuid.UUID) releasedState {
	t.Helper()
	var state releasedState
	if err := c.db.Raw(`
		SELECT execution.status AS execution, item.status AS item,
		       reservation.status AS hold, COALESCE(reservation.release_reason_code, '') AS reason
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_items AS item ON item.id = execution.evm_sweep_item_id
		  JOIN evm_sweep_fee_reservations AS reservation ON reservation.id = execution.fee_reservation_id
		 WHERE execution.id = ?`, executionID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func TestATronLegRejectedBeforeSendReleasesItsHoldAtOnce(t *testing.T) {
	f := newTronTRC20SweepFixture(t)
	prepared, _ := f.rejectTokenLegBeforeSend(t)
	ctx := context.Background()

	// The expiry proof is unavailable: the intent is live and the scanner lags.
	var unexpired bool
	if err := f.db.Raw(`
		SELECT expiration > clock_timestamp() FROM tron_sweep_transaction_intents
		 WHERE signed_transaction_intent_id = ?`, prepared.SignedIntentID).Scan(&unexpired).Error; err != nil || !unexpired {
		t.Fatalf("the fixture's intent must still be live: unexpired=%v err=%v", unexpired, err)
	}
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET scanner_lag = 5 WHERE blockchain_id = ?`, f.blockchainID)

	released, err := f.executions.TerminaliseExpiredUnsent(
		ctx, tronSweepFixtureOwner, []uuid.UUID{f.blockchainID})
	if err != nil {
		t.Fatalf("a leg rejected before send was not released: %v", err)
	}
	if released != prepared.ExecutionID {
		t.Fatalf("released %s, want the rejected token leg %s", released, prepared.ExecutionID)
	}
	state := readReleasedState(t, f.consolidationCore, prepared.ExecutionID)
	if state.Execution != "expired_unsent" || state.Item != "skipped" ||
		state.Hold != "released" || state.Reason != "rejected_before_send" {
		t.Fatalf("after the release: %+v, want expired_unsent / skipped / released for rejected_before_send", state)
	}
}

func TestAnXRPLLegRejectedBeforeSendReleasesItsHold(t *testing.T) {
	f := newXRPLSweepFixtureWithPolicies(t, quoteExpiringPolicies(t, xrplSweepPolicies(t), XRPLProfile.Namespace, xrplSweepFixtureReference))
	ctx := context.Background()
	f.enrol(t)
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	lease, err := f.executions.ClaimPreparation(
		ctx, xrplSweepFixtureOwner, 2*time.Minute, []uuid.UUID{f.blockchainID})
	if err != nil || lease == nil {
		t.Fatalf("claim the XRPL leg: lease=%v err=%v", lease, err)
	}
	prepared, err := f.executions.PrepareXRPLSignedAttempt(ctx, *lease, f.planning)
	if err != nil || prepared == nil {
		t.Fatalf("sign the XRPL leg: prepared=%v err=%v", prepared, err)
	}
	// The quote expires between signing and sending; the pre-send proof refuses.
	outwaitTheQuote()
	err = f.executions.BroadcastInitial(
		ctx, *prepared, 2*time.Minute, 15*time.Second,
		func(context.Context, []byte) (string, error) {
			t.Fatal("a leg that failed its pre-send proof was sent")
			return "", nil
		},
	)
	if !errors.Is(err, ErrInitialBroadcastRejected) {
		t.Fatalf("BroadcastInitial() = %v, want ErrInitialBroadcastRejected", err)
	}

	// Marked moved: the exit ends the next leg at once.
	if moved, err := movedBy(f.worker.TerminaliseExpired); err != nil || !moved {
		t.Fatalf("the XRPL exit refused a leg rejected before send (moved %t): %v", moved, err)
	}
	state := readReleasedState(t, f.consolidationCore, prepared.ExecutionID)
	if state.Execution != "expired_unsent" || state.Item != "skipped" ||
		state.Hold != "released" || state.Reason != "rejected_before_send" {
		t.Fatalf("after the release: %+v, want expired_unsent / skipped / released for rejected_before_send", state)
	}
}

// A node refusal is ambiguous (Tron's codes include "already accepted"): only the expiry proof may release it.
func TestASentLegIsNotReleasedByTheRejectionProof(t *testing.T) {
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	f.broadcaster.accepted, f.broadcaster.code = false, "SIGERROR"
	ctx := context.Background()
	if err := f.worker.ProcessNext(ctx); !errors.Is(err, ErrInitialBroadcastAmbiguous) {
		t.Fatalf("a node refusal = %v, want ErrInitialBroadcastAmbiguous", err)
	}
	if f.broadcaster.calls != 1 {
		t.Fatalf("%d sends, want the one the node refused", f.broadcaster.calls)
	}
	_, err := f.executions.TerminaliseExpiredUnsent(
		ctx, tronSweepFixtureOwner, []uuid.UUID{f.blockchainID})
	if !errors.Is(err, ErrNoExpiredUnsentExecution) {
		t.Fatalf("TerminaliseExpiredUnsent() on a sent, unexpired leg = %v, want nothing eligible", err)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'`, f.blockchainID); got != 1 {
		t.Fatalf("%d active holds, want the sent leg's hold kept", got)
	}
}
