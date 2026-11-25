package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/quarantine"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Each deposit wallet's own key, as production derives it.
type walletKeyResolver struct{ t *testing.T }

func (resolver walletKeyResolver) ResolveSourceSigner(
	_ context.Context, identity evmsweep.SourceSignerIdentity,
) (evmsweep.ResolvedSourceSigner, error) {
	return evmsweep.NewResolvedSourceSigner(
		sweepFixtureWalletSigner(resolver.t, identity.WalletMetaID, identity.WalletIndex),
		"local://fiatless-test/evm/sweep", "version-1")
}

// Ten wallets of one network swept natively, each leg's first send unanswered: ten reconciliation cases.
func driveTenSweepsToReconciliation(t *testing.T) (*gorm.DB, outboundAssetFixture, []uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	asset := seedOutboundAssetFixture(t, db)
	wallets := map[uuid.UUID]models.DepositWallet{}
	for range 10 {
		wallet := newSweepDepositWallet(t, db, asset)
		wallets[wallet.ID] = wallet
	}
	ensureSweepFixtureEnabled(t, db, asset)
	store, err := evmsweep.NewStore(db, sweepPolicySet(t, asset))
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.QueueSession(ctx, evmsweep.QueueSessionRequest{
		BlockchainID: asset.BlockchainID, ChainAssetID: asset.NativeAssetID,
		RequestToken: uuid.New(), CreatedBy: "ten-sweeps-test",
	})
	if err != nil {
		t.Fatalf("queue the session: %v", err)
	}
	planning, err := store.ClaimPlanningForNetworks(ctx, "ten-sweeps-planner", time.Minute,
		[]uuid.UUID{asset.BlockchainID})
	if err != nil {
		t.Fatalf("claim planning: %v", err)
	}
	if page, err := store.AdvancePlanningPage(ctx, *planning, 50); err != nil || !page.Completed || page.Enrolled != 10 {
		t.Fatalf("plan the ten wallets = %+v, %v", page, err)
	}
	var items []models.EVMSweepItem
	if err := db.Where("session_id = ? AND status = 'queued'", session.ID).Order("id").Find(&items).Error; err != nil ||
		len(items) != 10 {
		t.Fatalf("load the ten items: %d, %v", len(items), err)
	}
	var checkpoint models.ChainSyncCheckpoint
	if err := db.Where("blockchain_id = ? AND stream = ?", asset.BlockchainID, "live:evm:canonical:v1").
		Take(&checkpoint).Error; err != nil {
		t.Fatal(err)
	}
	var block models.ChainBlock
	if checkpoint.LastBlockID == nil || db.Where("id = ?", checkpoint.LastBlockID).Take(&block).Error != nil {
		t.Fatal("load the checkpoint block")
	}
	var sweepSession models.EVMSweepSession
	if err := db.Where("id = ?", session.ID).Take(&sweepSession).Error; err != nil {
		t.Fatal(err)
	}
	policyID := seedNativeObservationPolicy(t, db, asset.BlockchainID)
	account := createOutboundAccount(t, db, asset, asset.NativeAssetID)
	creditOutboundAccount(t, db, account, testutil.MustParseExactAmount("10"))
	for _, item := range items {
		wallet := wallets[item.DepositWalletID]
		observed := nativeObservationFixture{
			db: db, asset: asset, store: store, item: item, wallet: wallet, checkpoint: checkpoint, block: block,
			policyID: policyID,
		}
		observed.confirmedRaw = seedNativeObservationEffect(t, db, asset, wallet, block, policyID, "1")
		observation, _, err := store.ObserveNativeBalance(ctx, item.ID, nativeObservationNetwork(t, observed,
			"primary-rpc", &fakeNativeBalanceNode{chainID: big.NewInt(8453), balance: big.NewInt(1_000_000_000_000_000_000)}))
		if err != nil {
			t.Fatalf("observe wallet %s: %v", wallet.ID, err)
		}
		plan := newValidNativePlan(nativePlanFixture{nativeObservationFixture: observed, observation: observation,
			session: sweepSession})
		if err := db.Omit(clause.Associations).Create(&plan).Error; err != nil {
			t.Fatalf("plan wallet %s: %v", wallet.ID, err)
		}
		amount, err := ledger.ExactAmountFromAtomic(plan.MaximumFeeAtomic.Coefficient(), 18)
		if err != nil {
			t.Fatal(err)
		}
		if err := reserveSweepFee(db, item.SessionID, item.ID,
			newSweepFeeReservation(item, account, amount, &plan.ID, nil, plan.PlanGeneration)); err != nil {
			t.Fatalf("reserve wallet %s: %v", wallet.ID, err)
		}
	}
	executions, err := evmsweep.NewExecutionStore(db, sweepPolicySet(t, asset), walletKeyResolver{t: t})
	if err != nil {
		t.Fatal(err)
	}
	var cases []uuid.UUID
	for range items {
		lease, err := executions.ClaimPreparation(ctx, "ten-sweeps-preparer", time.Minute,
			[]uuid.UUID{asset.BlockchainID})
		if err != nil {
			t.Fatalf("claim a preparation: %v", err)
		}
		prepared, err := executions.PrepareSignedAttempt(ctx, *lease, nativeNonceObservation(t, db, *lease, 1))
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		if err := executions.BroadcastInitial(ctx, *prepared, 30*time.Second, time.Second,
			func(context.Context, []byte) (string, error) { return "", errors.New("rpc timeout") },
		); !errors.Is(err, evmsweep.ErrInitialBroadcastAmbiguous) {
			t.Fatalf("leave the send unanswered: %v", err)
		}
		var caseID uuid.UUID
		if err := db.Raw(`SELECT id FROM evm_sweep_reconciliation_cases WHERE evm_sweep_leg_execution_id = ?`,
			prepared.ExecutionID).Row().Scan(&caseID); err != nil {
			t.Fatalf("read the sweep case: %v", err)
		}
		cases = append(cases, caseID)
	}
	return db, asset, cases
}

// One sweep case among ten whose claim keeps conflicting is set aside; the nine others are claimed.
func TestASweepReconciliationCaseWhoseClaimKeepsFailingIsSetAsideAndTheOthersAreClaimed(t *testing.T) {
	t.Parallel()
	db, asset, cases := driveTenSweepsToReconciliation(t)
	poison := cases[6]
	testutil.MustExec(t, db, `CREATE FUNCTION test_refuse_sweep_case() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'the database refuses this sweep case' USING ERRCODE = '23514'; END $$`)
	testutil.MustExec(t, db, `CREATE TRIGGER test_refuse_sweep_case BEFORE UPDATE ON evm_sweep_reconciliation_cases
		FOR EACH ROW WHEN (NEW.id = '`+poison.String()+`'::uuid AND NEW.status = 'running')
		EXECUTE FUNCTION test_refuse_sweep_case()`)
	networks := []uuid.UUID{asset.BlockchainID}
	claim := func(runtime *gorm.DB) (*evmsweep.SweepReconciliationLease, error) {
		store, err := evmsweep.NewExecutionStore(runtime, sweepPolicySet(t, asset), walletKeyResolver{t: t})
		if err != nil {
			t.Fatal(err)
		}
		return store.ClaimSweepReconciliation(t.Context(), reconciliationWorker, time.Minute, networks)
	}
	claimed := map[uuid.UUID]bool{}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		refused := 0
		for round := 0; round < 20; round++ {
			lease, err := claim(runtime)
			if errors.Is(err, evmsweep.ErrNoSweepReconciliation) {
				break
			}
			if errors.Is(err, evmsweep.ErrSweepReconciliationConflict) {
				refused++
				continue
			}
			if err != nil {
				t.Fatalf("claim %d: %v", round, err)
			}
			claimed[lease.CaseID] = true
		}
		if refused != quarantine.Threshold || len(claimed) != 9 || claimed[poison] {
			t.Fatalf("%d claims refused and %d other cases claimed, want %d and nine", refused, len(claimed),
				quarantine.Threshold)
		}
		// A new process: only the database remembers the case.
		if _, err := claim(runtime); !errors.Is(err, evmsweep.ErrNoSweepReconciliation) {
			t.Fatalf("after a restart the claim = %v, want the set-aside case passed by", err)
		}
	})
	want := fmt.Sprintf("operator_attention/%d/sweep_reconciliation_claim_refused SQLSTATE 23514", quarantine.Threshold)
	if got := testutil.SetAsideState(t, db, quarantine.SweepReconciliation, poison); got != want {
		t.Fatalf("the poison case is %s, want %s", got, want)
	}
}

// A sweep case whose claim the database refused stayed first in line on every claim of its networks; now it waits
// for an operator after quarantine.Threshold claims.
func TestASweepReconciliationCaseWhoseClaimKeepsFailingIsSetAside(t *testing.T) {
	t.Parallel()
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
