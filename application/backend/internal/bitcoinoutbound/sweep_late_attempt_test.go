package bitcoinoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// BTCSWEEP-AF1: a lapsed worker's re-send committed after another replica closed the stranded sends and before its
// claim. The claim's re-drive closes it unknown under the run's lock instead of failing on the open-attempt index.
func TestALateSendOfALapsedWorkerIsClosedByTheNextClaim(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	_, runID := f.heldConsolidation(t,
		&scriptedNode{outcome: SendAmbiguous, err: errors.New("read tcp: connection reset by peer")}, &stubFees{rate: 10})
	ctx := context.Background()
	networks := []uuid.UUID{f.blockchainID}
	signer := f.sweepSigner(t)
	policy := SweepPolicy{
		MinimumSweepSat: f.sweepSettings().MinimumSweepSat, CoinLeaseDuration: 10 * time.Minute, ProviderID: "bitcoin-core",
	}

	f.lapseSweepLease(t, runID)
	slow, err := f.store.ClaimSweep(ctx, "replica-a", networks, time.Minute)
	if err != nil {
		t.Fatalf("the slow replica's claim: %v", err)
	}
	late, err := f.store.RedriveSweep(ctx, *slow, signer, 10, policy)
	if err != nil {
		t.Fatalf("the slow replica's re-drive: %v", err)
	}
	f.lapseSweepLease(t, runID)

	next, err := f.store.ClaimSweep(ctx, "replica-b", networks, time.Minute)
	if err != nil {
		t.Fatalf("the next claim: %v", err)
	}
	prepared, err := f.store.RedriveSweep(ctx, *next, signer, 10, policy)
	if err != nil {
		t.Fatalf("the next claim's re-drive = %v, want the late send closed and its own opened", err)
	}
	if prepared.IntentID != late.IntentID || prepared.AttemptID == late.AttemptID {
		t.Fatal("the next claim did not re-send the same version under an attempt of its own")
	}
	if got := f.scalar(t, `SELECT status || '/' || safe_error_code FROM bitcoin_sweep_broadcast_attempts WHERE id = ?`,
		late.AttemptID); got != "ambiguous/send_outcome_unknown" {
		t.Fatalf("the late send is %s, want ambiguous/send_outcome_unknown", got)
	}
	if _, err := f.store.SendSweep(ctx, late, func(context.Context, []byte) (SendOutcome, string, error) {
		return SendAccepted, "", nil
	}); !errors.Is(err, ErrSweepConflict) {
		t.Fatalf("the slow replica's late record = %v, want a conflict", err)
	}
	if got := f.scalar(t, `SELECT status FROM bitcoin_sweep_broadcast_attempts WHERE id = ?`,
		prepared.AttemptID); got != "started" {
		t.Fatalf("the next claim's own send is %s, want started", got)
	}
}
