package outbound

import (
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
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

// A person approved one payout, and the audit row of it names the payout's id alone. The api's database password can put
// no other payout under that id: it may not delete the row, and once a start-over of the network removed it, the old
// approval queues nothing written there again.
func TestAnApprovalQueuesNoOtherPayoutWrittenUnderItsID(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	testutil.MustExec(t, f.db, `UPDATE payout_approval_settings SET mode = 'manual'`)
	payout := uuid.New()
	write := func(runtime *gorm.DB, reference, destination, amount string) {
		t.Helper()
		testutil.MustExec(t, runtime, `
			INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, external_id, amount, destination_type,
			       destination_address, fee_policy, status, next_attempt_at, requested_by, approval_reason)
			VALUES (?, ?, ?, 'payout', ?, ?::numeric, 'address', ?, 'normal', 'needs_approval', NULL, 'kinds-test',
			        'manual')`,
			payout, f.network, f.native, reference, amount, destination)
	}
	approve := func(runtime *gorm.DB) error {
		return runtime.Exec(`
			UPDATE withdrawals SET status = 'queued', approved_by = (SELECT actor_id FROM audit_events WHERE target_id = ?),
			       approved_at = clock_timestamp(), next_attempt_at = clock_timestamp() WHERE id = ?`,
			payout.String(), payout).Error
	}
	asRuntime := func(steps func(runtime *gorm.DB)) {
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, steps)
	}
	asRuntime(func(runtime *gorm.DB) { write(runtime, "order-1", kindsDestination, "0.01") })
	testutil.ConsoleAuditEvent(t, f.db, "admin_console.withdrawals.approve", "withdrawal", payout.String(),
		map[string]any{"reason": "finance checked the customer"})
	asRuntime(func(runtime *gorm.DB) {
		if err := approve(runtime); err != nil {
			t.Fatalf("the payout the person approved: %v", err)
		}
		testutil.RequireRefusal(t, runtime.Exec(`DELETE FROM withdrawals WHERE id = ?`, payout).Error, "42501", "",
			"the api's role deletes an approved payout")
		testutil.MustExec(t, runtime, `
			UPDATE withdrawals SET status = 'failed', failure_code = 'test', failure_message = 'test',
			       completed_at = clock_timestamp(), next_attempt_at = NULL WHERE id = ?`, payout)
		testutil.MustExec(t, runtime, `SELECT public.purge_network_data(?, false)`, f.network)
		write(runtime, "order-2", kindsTreasury, "90")
		testutil.RequireRefusal(t, approve(runtime), "23514", "", "the removed payout's approval queues another payout")
	})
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
