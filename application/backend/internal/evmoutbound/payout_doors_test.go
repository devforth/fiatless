package evmoutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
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
	failed, err := opstest.Fail(t, fixture.db, fixture.prepared.WithdrawalID)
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
