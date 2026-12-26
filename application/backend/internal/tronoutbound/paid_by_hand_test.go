package tronoutbound

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// A payment someone sent by hand ends the payout it paid: one that never signed at once, one that signed once its
// transaction has expired.
func TestAPaymentByHandEndsATronPayout(t *testing.T) {
	t.Parallel()
	for name, sign := range map[string]func(t *testing.T, f adoptionFixture) (dies func()){
		"never signed": func(*testing.T, adoptionFixture) func() { return nil },
		"sent": func(t *testing.T, f adoptionFixture) func() {
			prepared := f.signAccepted(t, 3*time.Second)
			return func() { f.waitForExpiry(t, prepared.Expiration) }
		},
		"queued again after its send expired": func(t *testing.T, f adoptionFixture) func() {
			prepared := f.signAccepted(t, time.Second)
			f.waitForExpiry(t, prepared.Expiration)
			if err := f.worker(t).RecoverExpired(context.Background()); err != nil {
				t.Fatalf("requeue the expired send: %v", err)
			}
			if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "queued" {
				t.Fatalf("premise: the payout is %s, want queued", got)
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAdoptionFixture(t)
			paying := testutil.RecordPaymentByHand(t, f.db, f.withdrawalID, strings.Repeat("ab", 32), 1000, 1_100_000, 0)
			opstest.EndsOnATransferByHand(t, f.db, f.withdrawalID, paying, sign(t, f))
		})
	}
}

// The schema's own fence: the holds of a send that can still land do not go back as failed by an operator.
func TestTheHoldsOfATronSendThatCanLandStay(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	prepared := f.signAccepted(t, 3*time.Second)
	release := func() (err error) {
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			err = runtime.Exec(`
				UPDATE withdrawal_reservations
				   SET status = 'released', release_reason_code = 'failed_by_operator', released_by = 'by hand',
				       terminal_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE withdrawal_id = ? AND status = 'active'`, f.withdrawalID).Error
		})
		return err
	}
	testutil.RequireRefusal(t, release(), "55000",
		"a payout hold is released as failed by an operator only once nothing it signed can land",
		"release the holds of a live send")
	f.waitForExpiry(t, prepared.Expiration)
	if err := release(); err != nil {
		t.Fatalf("release the holds of an expired send: %v", err)
	}
}
