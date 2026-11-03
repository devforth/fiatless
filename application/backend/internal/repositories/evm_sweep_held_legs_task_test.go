package repositories_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// A top-up held again on its second claim ends its plan, as any second miss does: an outcome, not a failed cycle.
func TestATopUpsSecondHeldClaimEndsItsPlanWithoutFailingTheCycle(t *testing.T) {
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	f.outsideNonceAboveTheCursor(t)
	f.planAll(t)
	ctx := context.Background()
	for range 4 {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var failed []error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		// No reorg depth: the lane adopts nothing, so each claim of the top-up holds. The shortest lease the lane takes.
		lease := 6 * time.Second
		lane := f.runtimeLane(t, runtime, f.world, lease, 0)
		claim := func(times int) {
			for range times {
				if err := lane.ProcessNext(ctx); err != nil {
					failed = append(failed, err)
				}
			}
		}
		claim(3)
		time.Sleep(lease + 200*time.Millisecond)
		claim(2)
	})
	var topUp string
	if err := f.db.Raw(`SELECT status || '/' || COALESCE(attention_reason_code, '-') || '/' || attempt_count
		FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND kind = 'gas_top_up'`, f.asset.BlockchainID).
		Scan(&topUp).Error; err != nil {
		t.Fatal(err)
	}
	if topUp != "operator_attention/plan_expired_unsigned/2" || len(failed) != 0 {
		t.Fatalf("the top-up is %s after %d failed cycles %v; want its plan ended on its second held claim and no "+
			"cycle failed", topUp, len(failed), failed)
	}
}

// A hold whose drift row cannot be written is a failure, not an outcome: its cycle fails, naming the write.
func TestATopUpHoldWhoseDriftRowFailsFailsItsCycle(t *testing.T) {
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	f.outsideNonceAboveTheCursor(t)
	testutil.MustExec(t, f.db, `CREATE FUNCTION test_refuse_nonce_drift() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'the drift row is refused for this test'; END $$`)
	testutil.MustExec(t, f.db, `CREATE TRIGGER test_refuse_nonce_drift BEFORE INSERT OR UPDATE ON evm_treasury_nonce_drifts
		FOR EACH ROW EXECUTE FUNCTION test_refuse_nonce_drift()`)
	failed := f.claimTopUpOnce(t, f.world, 0)
	if signed, drifts := f.topUpNonce(t); signed != "-" || len(drifts) != 0 || len(failed) != 1 ||
		!errors.Is(failed[0], evmsweep.ErrExecutionNonceDrift) ||
		!strings.Contains(failed[0].Error(), "record the EVM treasury nonce drift") {
		t.Fatalf("the top-up signed at %s with drifts %v and failed cycles %v; want it unsigned and its cycle failed "+
			"on the drift row's write", signed, drifts, failed)
	}
}

// The drain world behind a provider whose pending count is one over the chain's for every address but the treasury.
type overCountedDeposits struct{ *drainWorld }

func (n *overCountedDeposits) PendingNonceAt(ctx context.Context, account common.Address) (uint64, error) {
	pending, err := n.drainWorld.PendingNonceAt(ctx, account)
	if err != nil || account == common.HexToAddress(sweepTreasuryAddress) {
		return pending, err
	}
	return pending + 1, nil
}

// Four deposit addresses' legs held back to back, as a provider answering their counts one over holds them, three
// first legs and one above its cursor: each claim waits, named, and the scheduled broadcast task fails no cycle, so
// its health never reads as a failing lane (three in a row un-ready /readyz) for a wait that clears by itself.
func TestHeldDepositLegsFailNoBroadcastCycle(t *testing.T) {
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	wallets := []models.DepositWallet{f.nativeWallet}
	for range 3 {
		wallet := newSweepDepositWallet(t, f.db, f.asset)
		f.seedDeposit(t, wallet, f.asset.NativeAssetID, 18, "1")
		wallets = append(wallets, wallet)
	}
	// Swept before: its cursor stands at 0, below its count one over.
	testutil.MustExec(t, f.db, `
		INSERT INTO evm_account_nonce_states (
			id, blockchain_id, address, next_nonce, observed_pending_nonce, observed_at, version, metadata)
		VALUES (?, ?, ?, 0, 0, clock_timestamp(), 0, '{}'::jsonb)`,
		uuid.New(), f.asset.BlockchainID, strings.ToLower(*wallets[3].Address))
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := runtime.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	f.sweeps = f.runtimeLane(t, runtime, &overCountedDeposits{f.world}, 2*time.Minute, 64)
	ctx := context.Background()
	f.planAll(t)
	for range 10 {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	reserved := func() int64 {
		return f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE blockchain_id = ? AND chain_asset_id = ?
			AND status = 'reserved'`, f.asset.BlockchainID, f.asset.NativeAssetID)
	}
	if got := reserved(); got != int64(len(wallets)) {
		t.Fatalf("%d native items reserved, want %d:\n%s", got, len(wallets), f.sweepReport(t))
	}

	logs := captureSweepLaneLog(t)
	tasks.UseHeartbeats(f.db)
	t.Cleanup(func() { tasks.UseHeartbeats(nil) })
	var broadcast *tasks.Task
	scheduled := f.sweeps.Tasks(evmsweep.SweepTaskConfig{
		Owner: "drain-lane", LeaseDuration: 2 * time.Minute, PlanningPageSize: 100, PollInterval: time.Second,
	})
	for index := range scheduled {
		if scheduled[index].Name == "canonical-evm-sweep-broadcast" {
			broadcast = &scheduled[index]
		}
	}
	if broadcast == nil {
		t.Fatal("the lane schedules no canonical-evm-sweep-broadcast task")
	}
	cadence := 50 * time.Millisecond
	broadcast.CycleDelay = &cadence
	scheduler, err := gocron.NewScheduler()
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.Schedule(scheduler, *broadcast); err != nil {
		t.Fatal(err)
	}
	claimed := func() int64 {
		return f.scalar(t, `SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ?
			AND kind = 'native_transfer' AND attempt_count > 0`, f.asset.BlockchainID)
	}
	// The longest failure streak readiness saw: three in a row un-ready /readyz.
	var streak int64
	watch := func() {
		var now int64
		_ = f.db.Raw(`SELECT consecutive_failures FROM task_health WHERE task_name = ?`, broadcast.Name).Row().Scan(&now)
		streak = max(streak, now)
	}
	scheduler.Start()
	for deadline := time.Now().Add(30 * time.Second); claimed() < int64(len(wallets)); watch() {
		if time.Now().After(deadline) {
			_ = scheduler.Shutdown()
			t.Fatalf("%d of %d held legs claimed in 30s:\n%s", claimed(), len(wallets), f.sweepReport(t))
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(10 * cadence)
	watch()
	if err := scheduler.Shutdown(); err != nil {
		t.Fatal(err)
	}

	var health struct{ Runs, Successes, Failures, Streak int64 }
	if err := f.db.Raw(`SELECT run_count AS runs, success_count AS successes, failure_count AS failures,
		consecutive_failures AS streak FROM task_health WHERE task_name = ?`, broadcast.Name).Scan(&health).Error; err != nil {
		t.Fatal(err)
	}
	signed := f.scalar(t, `SELECT count(*) FROM evm_sweep_signed_transaction_intents AS intent
		JOIN evm_sweep_leg_executions AS execution ON execution.id = intent.evm_sweep_leg_execution_id
		WHERE execution.blockchain_id = ? AND execution.kind = 'native_transfer'`, f.asset.BlockchainID)
	if health.Runs == 0 || health.Failures != 0 || streak != 0 || signed != 0 {
		t.Fatalf("the broadcast task's health is %+v, its longest failure streak %d, with %d native legs signed; "+
			"want every held claim an outcome: no failed cycle and nothing signed", health, streak, signed)
	}
	logged := logs.String()
	first := strings.Count(logged, "an EVM deposit address's first sweep waits")
	ahead := strings.Count(logged, "an EVM deposit address's pending nonce is above the gateway's next one")
	want := "address=" + strings.ToLower(*wallets[3].Address) + " pending_nonce=1 next_nonce=0"
	if first != len(wallets)-1 || ahead != 1 || !strings.Contains(logged, want) {
		t.Fatalf("named %d first-leg holds and %d above the cursor, want %d and 1 with %s:\n%s",
			first, ahead, len(wallets)-1, want, logged)
	}
}
