package outbound

import (
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// A payout that waits for approval is no lane's work: the claim passes it over until an operator approves it.
func TestNoClaimTakesAPayoutThatWaitsForApproval(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	held := f.payout(t, f.native, "2.5")
	// As the create leaves a held payout: no next attempt, with its reason.
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE withdrawals SET status = 'needs_approval', next_attempt_at = NULL,
			       approval_reason = 'every payout needs an operator''s approval'
			 WHERE id = ?`, held)
	})
	if _, err := f.claimOn(f.store, false); !errors.Is(err, ErrNoWork) {
		t.Fatalf("the treasury's claim with only a held payout = %v, want no work", err)
	}
	testutil.MustExec(t, f.db, `
		UPDATE withdrawals SET status = 'queued', approved_by = 'owner@example.test', approved_at = clock_timestamp(),
		       next_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, held)
	if got := f.claim(t, false).WithdrawalID; got != held {
		t.Fatalf("once approved the claim took %s, want the payout %s", got, held)
	}
}
