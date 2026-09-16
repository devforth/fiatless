package bitcoinoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A Bitcoin withdrawal that cannot be funded yet is WAITING, not failing. The
// treasury's coins are routinely all reserved for a moment: a burst of payouts
// takes them, and the change from the first does not become spendable until its
// transaction confirms. That window is ordinary operation, not a fault.
//
// The claim spends an attempt before anyone knows whether coins exist, so ten
// turns of that window retire the payout permanently with
// failed/attempts_exhausted while the treasury is solvent. Observed live on
// signet: three payouts issued together, two settled, the third burned all ten
// attempts and died with 1,375,375 sat sitting available.
//
// internal/outbound/claim.go already carries this lesson for the scanner-lag
// precondition, in a comment that names the Tron payout it killed: "DO NOT SPEND
// AN ATTEMPT ON A PRECONDITION... the same condition is asked BEFORE claiming,
// where it makes the withdrawal wait instead of fail." ClaimOptions.CandidateFilter
// is the seam that exists for exactly this, and the Bitcoin lane passes only
// fencedCandidateFilter, which is silent about coins.
func TestAWithdrawalWaitingForCoinsKeepsItsAttempts(t *testing.T) {
	f := newOutboundFixture(t)
	// Deliberately NOT funded. newOutboundFixture seeds the withdrawal and the
	// signer binding but no bitcoin_utxos row, which is the treasury with every
	// coin momentarily reserved elsewhere.
	ctx := context.Background()
	networks := []uuid.UUID{f.blockchainID}

	// The ceiling is what makes this a money bug rather than a counter bug: the
	// fixture's withdrawal has a finite budget, and an unfunded wait must not
	// eat it. Read it rather than assuming ten.
	ceiling := f.scalar(t, `SELECT max_attempts::text FROM withdrawals WHERE id = ?`,
		f.withdrawalID)
	if ceiling == "" || ceiling == "0" {
		t.Fatalf("withdrawal has max_attempts %q; the test proves nothing", ceiling)
	}

	// Three turns of the worker loop's unfunded path: claim, discover there is
	// nothing to select, release. More turns would only make the arithmetic
	// louder.
	for round := 1; round <= 3; round++ {
		execution, err := f.store.Claim(ctx, "coin-starved-worker", networks, time.Minute)
		if err != nil {
			if errors.Is(err, ErrNoWork) {
				continue // correct: an unfundable withdrawal is not claimable
			}
			t.Fatalf("round %d: claim: %v", round, err)
		}
		// Exactly what Worker.ProcessNext does when the selector finds nothing:
		// release the claim, record why, and come back later.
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

	// Anti-vacuity: the withdrawal must still be a live candidate. A test that
	// passed because the row had been parked, cancelled or left in `signing`
	// would prove the opposite of what it claims.
	if status := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); status != "queued" {
		t.Fatalf("withdrawal is %s after three unfunded turns, want queued", status)
	}
}
