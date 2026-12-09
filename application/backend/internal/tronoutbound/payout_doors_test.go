package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func (f adoptionFixture) failPayout(t *testing.T, withdrawalID uuid.UUID) (ops.FailedPayout, error) {
	t.Helper()
	var (
		failed ops.FailedPayout
		err    error
	)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		failed, err = ops.FailPayout(context.Background(), runtime, ops.FailPayoutRequest{
			WithdrawalID: withdrawalID, Operator: "operator@example.test", Reason: "the token was delisted",
		})
	})
	return failed, err
}

// Before, a payout of a token no longer enabled for withdrawals waited set aside for good; Retry only sent it back
// into the same refusal. The door fails it, and the lane pays the others as before.
func TestAPayoutOfADelistedTokenIsFailedByTheDoorOnceSetAside(t *testing.T) {
	f := newAdoptionFixture(t)
	f.park(t, f.withdrawalID)
	poison := f.seedTRC20Payout(t)
	mustExec(t, f.db, `UPDATE chain_assets SET withdraw_enabled = false WHERE id = ?`, poison.assetID)
	other := f.seedPayout(t, f.assetID, "1")
	node := &treasuryNode{trx: plentySun, tokens: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for claim := 1; claim <= quarantine.Threshold; claim++ {
			if err := worker.ProcessNext(context.Background()); !errors.Is(err, ErrNotAdmitted) {
				t.Fatalf("claim %d = %v, want the delisted token refused", claim, err)
			}
		}
	})
	if got := testutil.SetAsideState(t, f.db, quarantine.Payout, poison.withdrawalID); got !=
		fmt.Sprintf("operator_attention/%d/%s", quarantine.Threshold, notAdmittedCode) {
		t.Fatalf("the delisted payout is %s, want set aside", got)
	}
	failed, err := f.failPayout(t, poison.withdrawalID)
	if err != nil || !failed.SetAside || failed.ReleasedHolds != 0 {
		t.Fatalf("door = %+v, %v; want the set-aside payout failed", failed, err)
	}
	if got := f.text(t, `SELECT status || '/' || failure_code FROM withdrawals WHERE id = ?`, poison.withdrawalID); got !=
		"failed/failed_by_operator" || testutil.SetAsideState(t, f.db, quarantine.Payout, poison.withdrawalID) != "none" {
		t.Fatalf("the delisted payout is %s, want failed with its case ended", got)
	}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
	if got := f.payoutStates(t, []uuid.UUID{other}); got != "broadcast/1" || node.sent != 1 {
		t.Fatalf("the other payout is %s after %d sends, want paid", got, node.sent)
	}
}

// A queued payout that kept a signed Tron transaction's holds is failed only once the chain is past its expiration.
func TestThePayoutDoorWaitsUntilATronSendIsProvenAbsent(t *testing.T) {
	f := newAdoptionFixture(t)
	prepared := f.signAmbiguously(t, 2*time.Second)
	// No lane does this; the door must still refuse it.
	mustExec(t, f.db, `
		UPDATE withdrawals SET status = 'queued', next_attempt_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for range quarantine.Threshold {
			if err := quarantine.Fail(runtime, quarantine.Item{
				Lane: quarantine.Payout, ID: f.withdrawalID, BlockchainID: f.blockchainID,
			}, "payout_claim_refused"); err != nil {
				t.Fatal(err)
			}
		}
	})
	_, err := f.failPayout(t, f.withdrawalID)
	var refusal *ops.FailPayoutRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.FailPayoutSendMayLand {
		t.Fatalf("before the expiration: %v, want %s", err, ops.FailPayoutSendMayLand)
	}
	if got := f.activeHolds(t); got != 2 {
		t.Fatalf("active holds = %d after the refused door, want both", got)
	}

	f.waitForExpiry(t, prepared.Expiration)
	failed, err := f.failPayout(t, f.withdrawalID)
	if err != nil || failed.ReleasedHolds != 2 {
		t.Fatalf("past the expiration: %+v, %v; want failed with both holds released", failed, err)
	}
	if got := f.activeHolds(t); got != 0 {
		t.Fatalf("active holds = %d, want none", got)
	}
}
