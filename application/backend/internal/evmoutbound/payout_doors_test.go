package evmoutbound

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Set-aside items the console's Home lists, read as the console's role with its own SQL.
func consoleSetAsideItems(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var listed int64
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		if err := admin.Raw(`SELECT count(*) FROM (` + testutil.ConsoleSetAsideSQL(t, "SET_ASIDE_SQL") + `) AS listed`).
			Scan(&listed).Error; err != nil {
			t.Fatal(err)
		}
	})
	return listed
}

// Before, a case resolved by hand while set aside stayed listed, and the payout whose bytes landed was not adopted
// until Retry; ResolveCase now ends the case, so adoption takes it.
func TestAPayoutWhoseSetAsideCaseIsResolvedByHandIsAdoptedOnItsLanding(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	escalateByRefusedResends(t, fixture)
	landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, fixture.prepared.TxHash, "detected")
	repair := refuseLaneItem(t, fixture.db, "outbound_reconciliation_cases", fixture.caseID, "NEW.status = 'resolved'")
	adopt := func() error {
		var err error
		testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			_, err = runtimeStore(t, runtime).AdoptLandedWithdrawal(t.Context(), "adopter", time.Minute,
				[]uuid.UUID{fixture.blockchainID})
		})
		return err
	}
	for round := 1; round <= quarantine.Threshold; round++ {
		if err := adopt(); err == nil || errors.Is(err, ErrNothingLanded) {
			t.Fatalf("adoption %d = %v, want refused", round, err)
		}
	}
	if got := testutil.SetAsideState(t, fixture.db, quarantine.Reconciliation, fixture.caseID); !strings.HasPrefix(got,
		"operator_attention/") || consoleSetAsideItems(t, fixture.db) != 1 {
		t.Fatalf("the landed case is %s, want it set aside and listed", got)
	}
	repair()
	closeCaseByHand(t, fixture, ops.CaseCancelled)
	if got := testutil.SetAsideState(t, fixture.db, quarantine.Reconciliation, fixture.caseID); got != "none" ||
		consoleSetAsideItems(t, fixture.db) != 0 {
		t.Fatalf("the case closed by hand is %s, want it no longer set aside nor listed", got)
	}
	if err := adopt(); err != nil {
		t.Fatalf("adopt the payout once its case was closed: %v", err)
	}
	if after := loadAdoptedPayout(t, fixture); after.Withdrawal != "broadcast" || after.WithdrawalHash == nil ||
		*after.WithdrawalHash != fixture.prepared.TxHash {
		t.Fatalf("the landed payout is %+v, want broadcast on its own hash", after)
	}
}

// Before, the payout failed but its set-aside cases stayed listed and kept the alert up until Retry.
func TestTheConsumedNonceDoorEndsThePayoutsSetAsideCases(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
	signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	reconcilePayouts(t, fixture.preparationFixture, consumedNonceNode(signed), 1)
	sinkProofs(t, fixture.db, fixture.blockchainID)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for range quarantine.Threshold {
			for _, item := range []quarantine.Item{
				{Lane: quarantine.Reconciliation, ID: fixture.caseID, BlockchainID: fixture.blockchainID},
				{Lane: quarantine.Payout, ID: fixture.prepared.WithdrawalID, BlockchainID: fixture.blockchainID},
			} {
				if err := quarantine.Fail(runtime, item, "claim_refused SQLSTATE 23514"); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	if listed := consoleSetAsideItems(t, fixture.db); listed != 2 {
		t.Fatalf("the console lists %d set-aside items, want the case and the payout", listed)
	}
	failed, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
		fixture.prepared.WithdrawalID))
	if err != nil || failed.Status != "failed" {
		t.Fatalf("the door = %+v, %v", failed, err)
	}
	for _, item := range []struct {
		lane string
		id   uuid.UUID
	}{{quarantine.Reconciliation, fixture.caseID}, {quarantine.Payout, fixture.prepared.WithdrawalID}} {
		if got := testutil.SetAsideState(t, fixture.db, item.lane, item.id); got != "none" {
			t.Errorf("the failed payout's %s item is still %s", item.lane, got)
		}
	}
	if listed := consoleSetAsideItems(t, fixture.db); listed != 0 {
		t.Fatalf("the console still lists %d set-aside items for a failed payout", listed)
	}
}
