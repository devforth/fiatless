package bitcoinoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestAWithdrawalWaitingForCoinsKeepsItsAttempts(t *testing.T) {
	f := newOutboundFixture(t)
	// Deliberately unfunded: every treasury coin momentarily reserved elsewhere.
	ctx := context.Background()
	networks := []uuid.UUID{f.blockchainID}

	ceiling := f.scalar(t, `SELECT max_attempts::text FROM withdrawals WHERE id = ?`,
		f.withdrawalID)
	if ceiling == "" || ceiling == "0" {
		t.Fatalf("withdrawal has max_attempts %q; the test proves nothing", ceiling)
	}

	for round := 1; round <= 3; round++ {
		execution, err := f.store.Claim(ctx, "coin-starved-worker", networks, time.Minute)
		if err != nil {
			if errors.Is(err, ErrNoWork) {
				continue // correct: an unfundable withdrawal is not claimable
			}
			t.Fatalf("round %d: claim: %v", round, err)
		}
		if err := f.store.ReleaseClaim(
			ctx, execution.Lease, time.Millisecond, CodeInsufficientFunds,
		); err != nil {
			t.Fatalf("round %d: release: %v", round, err)
		}
		time.Sleep(5 * time.Millisecond) // let next_attempt_at fall due
	}

	spent := f.scalar(t, `SELECT attempt_count::text FROM withdrawals WHERE id = ?`,
		f.withdrawalID)
	if spent != "0" {
		t.Fatalf("waiting for coins spent %s of %s attempts; a solvent treasury "+
			"with its coins briefly reserved retires the payout as "+
			"failed/attempts_exhausted", spent, ceiling)
	}

	if status := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); status != "queued" {
		t.Fatalf("withdrawal is %s after three unfunded turns, want queued", status)
	}
}
