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
	testutil.ConsoleAuditEvent(t, f.db, "admin_console.withdrawals.approve", "withdrawal", held.String(),
		map[string]any{"reason": "finance checked the customer"})
	testutil.MustExec(t, f.db, `
		UPDATE withdrawals SET status = 'queued', approved_by = 'owner@example.test', approved_at = clock_timestamp(),
		       next_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, held)
	if got := f.claim(t, false).WithdrawalID; got != held {
		t.Fatalf("once approved the claim took %s, want the payout %s", got, held)
	}
}

// An address a payout paid becomes known only days after that payout confirmed (the approval's known_after_days, 3 as
// shipped), so a few small payouts cannot make it known before an operator could see them: confirmed now, or 3 days
// less a minute ago, it is new; 3 days and a minute ago, known.
func TestAPaidAddressIsKnownOnlyDaysAfterItsPayoutConfirmed(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	payout := f.payout(t, f.native, "2")
	paid := f.send(t, f.store, f.claim(t, false), "1")
	f.land(t, paid.TxHash, kindsTreasury, "0.5", true)
	if err := f.settle(); err != nil {
		t.Fatal(err)
	}
	known := func(what string, want bool) {
		t.Helper()
		var got bool
		if err := f.db.Raw(`SELECT public.payout_destination_known(?, ?, NULL)`, f.network, kindsDestination).
			Scan(&got).Error; err != nil || got != want {
			t.Fatalf("%s: the address is known = %v (%v), want %v", what, got, err, want)
		}
	}
	known("its payout confirmed now", false)
	confirmedAgo := func(age string) {
		testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `
				UPDATE withdrawals SET created_at = created_at - interval '10 days',
				       completed_at = clock_timestamp() - ?::interval
				 WHERE id = ? AND status = 'confirmed'`, age, payout)
		})
	}
	confirmedAgo("3 days -1 minute")
	known("its payout confirmed 3 days less a minute ago", false)
	confirmedAgo("3 days 1 minute")
	known("its payout confirmed 3 days and a minute ago", true)
}
