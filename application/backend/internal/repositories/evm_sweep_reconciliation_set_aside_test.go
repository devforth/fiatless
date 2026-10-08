package repositories_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/quarantine"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A sweep case whose claim the database refused stayed first in line on every claim of its networks; now it waits
// for an operator after quarantine.Threshold claims.
func TestASweepReconciliationCaseWhoseClaimKeepsFailingIsSetAside(t *testing.T) {
	fixture, prepared := driveSweepToReconciliation(t)
	var caseID uuid.UUID
	if err := fixture.db.Raw(`SELECT id FROM evm_sweep_reconciliation_cases WHERE evm_sweep_leg_execution_id = ?`,
		prepared.ExecutionID).Row().Scan(&caseID); err != nil {
		t.Fatalf("read the sweep case: %v", err)
	}
	testutil.MustExec(t, fixture.db, `CREATE FUNCTION test_refuse_sweep_case() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'the database refuses this sweep case' USING ERRCODE = '23514'; END $$`)
	testutil.MustExec(t, fixture.db, `CREATE TRIGGER test_refuse_sweep_case BEFORE UPDATE ON evm_sweep_reconciliation_cases
		FOR EACH ROW WHEN (NEW.id = '`+caseID.String()+`'::uuid AND NEW.status = 'running')
		EXECUTE FUNCTION test_refuse_sweep_case()`)
	networks := []uuid.UUID{fixture.asset.BlockchainID}
	claim := func(runtime *gorm.DB) (*evmsweep.SweepReconciliationLease, error) {
		store, err := evmsweep.NewExecutionStore(runtime, sweepPolicySet(t, fixture.asset), fixture.resolver)
		if err != nil {
			t.Fatal(err)
		}
		return store.ClaimSweepReconciliation(t.Context(), reconciliationWorker, time.Minute, networks)
	}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for round := 1; round <= quarantine.Threshold; round++ {
			if _, err := claim(runtime); !errors.Is(err, evmsweep.ErrSweepReconciliationConflict) {
				t.Fatalf("claim %d = %v, want the case refused", round, err)
			}
		}
		// A new process: only the database remembers the case.
		if _, err := claim(runtime); !errors.Is(err, evmsweep.ErrNoSweepReconciliation) {
			t.Fatalf("after a restart the claim = %v, want the set-aside case passed by", err)
		}
	})
	want := fmt.Sprintf("operator_attention/%d/sweep_reconciliation_claim_refused SQLSTATE 23514", quarantine.Threshold)
	if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepReconciliation, caseID); got != want {
		t.Fatalf("the sweep case is %s, want %s", got, want)
	}

	testutil.ReturnSetAside(t, fixture.db, caseID)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, err := claim(runtime); !errors.Is(err, evmsweep.ErrSweepReconciliationConflict) {
			t.Fatalf("the returned case's claim = %v, want it taken and refused again", err)
		}
		if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepReconciliation, caseID); got !=
			"counting/1/sweep_reconciliation_claim_refused SQLSTATE 23514" {
			t.Fatalf("after the door the case is %s, want a new run", got)
		}
		testutil.MustExec(t, fixture.db, `DROP TRIGGER test_refuse_sweep_case ON evm_sweep_reconciliation_cases`)
		lease, err := claim(runtime)
		if err != nil || lease.CaseID != caseID {
			t.Fatalf("claim the repaired case = %v", err)
		}
	})
	if got := testutil.SetAsideState(t, fixture.db, quarantine.SweepReconciliation, caseID); got != "none" {
		t.Fatalf("the claimed case still carries %s", got)
	}
}
