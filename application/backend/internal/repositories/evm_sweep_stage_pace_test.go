package repositories_test

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
)

func evmSweepTask(t *testing.T, worker *evmsweep.SweepWorker, stage string) tasks.Task {
	t.Helper()
	for _, task := range worker.Tasks(evmsweep.SweepTaskConfig{
		Owner: "drain-lane", LeaseDuration: 2 * time.Minute, PlanningPageSize: 100, PollInterval: 30 * time.Second,
	}) {
		if strings.HasSuffix(task.Name, "-"+stage) {
			return task
		}
	}
	t.Fatalf("no EVM sweep %s task", stage)
	return tasks.Task{}
}

// The EVM unpreparable exit, database-only, runs again at once after a run that parked a leg, until one parks none.
func TestTheEVMUnpreparableExitRunsAgainAfterAParkedLeg(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)
	ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)
	funded := &fakeERC20BalanceNode{
		chainID: big.NewInt(8453), tokenBalance: big.NewInt(2_000_000),
		nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
	}
	above := new(big.Int).Add(twoLegLegFeeCeiling(t, fixture, "token_transfer"), big.NewInt(1))
	driveTokenLegToItsAttemptCeiling(t, fixture, funded, []uuid.UUID{fixture.asset.BlockchainID}, above)
	unpreparable := evmSweepTask(t, newSweepWorkerOverNode(
		t, fixture.db, fixture.asset, &unobservableSweepNode{}, fixture.resolver), "unpreparable")
	for run, want := range []bool{true, false} {
		if err := unpreparable.Do(context.Background()); err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if again := unpreparable.Again(); again != want {
			t.Fatalf("run %d asked to run again %t, want %t: only a run that parked a leg goes on", run, again, want)
		}
	}
}

// R27-SCALE-RESERVE: the EVM reserve lane runs again at once while its runs take items, so one tick reserves every
// ready wallet; it reserved one a tick, 8,640 a day. R28-SCALE-POLICY-RELEASE: the tick asks the chain id once, not
// before every balance read and quote.
func TestOneEVMReserveTickReservesEveryReadyWallet(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR NO KEY UPDATE")
	f.planAll(t)
	reserve := evmSweepTask(t, f.sweeps, "reserve")
	f.world.mu.Lock()
	f.world.chainIDCalls = 0
	f.world.mu.Unlock()
	runs := 0
	for again := true; again; again = reserve.Again != nil && reserve.Again() {
		runs++
		if err := reserve.Do(context.Background()); err != nil {
			t.Fatalf("reserve run %d: %v", runs, err)
		}
	}
	if !f.bothReserved(t) {
		t.Fatalf("one reserve tick of %d runs left the native wallet %s and the token wallet %s, want both reserved",
			runs, f.itemStatus(t, f.nativeWallet.ID, f.asset.NativeAssetID),
			f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID))
	}
	f.world.mu.Lock()
	defer f.world.mu.Unlock()
	if f.world.chainIDCalls != 1 {
		t.Fatalf("one reserve tick that reserved both wallets asked the chain id %d times, want once", f.world.chainIDCalls)
	}
}
