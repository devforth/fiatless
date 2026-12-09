package tronoutbound

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func (f adoptionFixture) setFrozen(t *testing.T, assetID uuid.UUID, frozen bool) {
	t.Helper()
	status, reason := "active", any(nil)
	if frozen {
		status, reason = "frozen", "operator_frozen"
	}
	mustExec(t, f.db, `
		UPDATE ledger_accounts SET status = ?, status_reason_code = ?,
		       lock_version = lock_version + 1, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND chain_asset_id = ?`, status, reason, f.blockchainID, assetID)
}

// Freezes a payout's own account inside its claim, as a fence landing just after the claim would.
func freezeOnClaim(t *testing.T, db *gorm.DB) (stop func()) {
	t.Helper()
	mustExec(t, db, `
		CREATE FUNCTION test_freeze_on_claim() RETURNS trigger
		LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
		BEGIN
			UPDATE ledger_accounts
			   SET status = 'frozen', status_reason_code = 'operator_frozen',
			       lock_version = lock_version + 1, updated_at = clock_timestamp()
			 WHERE chain_asset_id = NEW.chain_asset_id AND status = 'active';
			RETURN NULL;
		END $$`)
	mustExec(t, db, `
		CREATE TRIGGER test_freeze_on_claim AFTER UPDATE ON withdrawals FOR EACH ROW
		WHEN (OLD.status = 'queued' AND NEW.status = 'signing') EXECUTE FUNCTION test_freeze_on_claim()`)
	return func() { mustExec(t, db, `DROP TRIGGER test_freeze_on_claim ON withdrawals`) }
}

const payoutRow = `
	SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, '-') || '/' ||
	       COALESCE(last_error, '-') || '/' ||
	       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active')
	  FROM withdrawals AS w WHERE id = ?`

// A reorg fence freezes an account and lifts: the payout waits unclaimed through it and pays once it thaws.
func TestATronPayoutWhoseAccountIsFrozenWaitsUnclaimedAndPaysOnceItThaws(t *testing.T) {
	t.Parallel()
	for name, frozenAccount := range map[string]func(t *testing.T, f adoptionFixture) (withdrawal, asset uuid.UUID){
		"TRX, its own account": func(t *testing.T, f adoptionFixture) (uuid.UUID, uuid.UUID) {
			return f.withdrawalID, f.assetID
		},
		"TRC-20, its token account": func(t *testing.T, f adoptionFixture) (uuid.UUID, uuid.UUID) {
			payout := f.seedTRC20Payout(t)
			f.park(t, f.withdrawalID)
			return payout.withdrawalID, payout.assetID
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			withdrawalID, assetID := frozenAccount(t, f)
			f.setFrozen(t, assetID, true)
			node := &treasuryNode{trx: plentySun, tokens: plentySun}
			f.asRuntime(t, node, func(_ *Store, worker *Worker) {
				f.cycle(t, worker, 2)
				if got := f.text(t, payoutRow, withdrawalID); got != "queued/0/-/-/0" {
					t.Fatalf("while frozen = %s, want queued/0/-/-/0", got)
				}
				f.setFrozen(t, assetID, false)
				f.cycle(t, worker, 1)
			})
			f.assertPaid(t, withdrawalID, node)
		})
	}
}

// A freeze after the claim is contention, not a delivery: the claim goes back refunded and the payout waits for the thaw.
func TestATronPayoutFrozenAfterItsClaimIsReleasedAndWaits(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	stop := freezeOnClaim(t, f.db)
	node := &treasuryNode{trx: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the frozen cycle = %v, want the claim deferred without failing the cycle", err)
		}
		stop()
		f.cycle(t, worker, 1)
		if got := f.text(t, payoutRow, f.withdrawalID); got != "queued/0/-/ledger_account_frozen/0" {
			t.Fatalf("while frozen = %s, want queued/0/-/ledger_account_frozen/0", got)
		}
		f.setFrozen(t, f.assetID, false)
		f.cycle(t, worker, 1)
	})
	if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast/1" {
		t.Fatalf("once thawed = %s, want broadcast/1", got)
	}
	if node.sent != 1 {
		t.Fatalf("sent %d times, want once, after the thaw", node.sent)
	}
}

// The reservation guard reads the checkpoint again after the claim's gate: a scanner fallen behind since is
// back-pressure, so the claim goes back with its attempt refunded and the payout pays once the guard admits it.
func TestATronPayoutTheReservationGuardRefusesAfterItsClaimSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	stop := testutil.FallBehindAtReservation(t, f.db)
	node := &treasuryNode{trx: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := 0; cycle < 3; cycle++ {
			// The deferral reports the refusal; the row is what must say it waits.
			_ = worker.ProcessNext(context.Background())
			if got := f.text(t, payoutRow, f.withdrawalID); got != "queued/0/-/canonical_checkpoint_unavailable/0" {
				t.Fatalf("cycle %d = %s, want queued/0/-/canonical_checkpoint_unavailable/0", cycle, got)
			}
		}
		stop()
		f.cycle(t, worker, 1)
	})
	f.assertPaid(t, f.withdrawalID, node)
}
