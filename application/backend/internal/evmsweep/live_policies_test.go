package evmsweep

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
)

// The fixture's thresholds, as the network's defaults: the values have their own table test.
func fixtureDefaults(_, _ string, standard models.AssetStandard, _ string) (string, string, bool) {
	if standard == models.AssetStandardNative {
		return "0.000001", "0", true
	}
	return "1", "0", true
}

func tronFixtureNetwork(blockchainID uuid.UUID) PolicyNetwork {
	return PolicyNetwork{
		BlockchainID: blockchainID, Namespace: TronProfile.Namespace, Reference: tronSweepFixtureReference,
		ReferenceMaxBlockGap: TronReferenceMaxBlockGap,
	}
}

// What composition builds: one holder the planner and the executor share, the network's defaults written first.
func (f *tronTRC20SweepFixture) composeLive(t *testing.T) *LivePolicies {
	t.Helper()
	live, err := NewLivePolicies(context.Background(), f.db, []PolicyNetwork{tronFixtureNetwork(f.blockchainID)},
		func(ctx context.Context) error {
			_, err := ops.ReconcileSweepDefaults(ctx, f.db, []uuid.UUID{f.blockchainID}, fixtureDefaults,
				ValidateEnteredPolicy)
			return err
		})
	if err != nil {
		t.Fatalf("compose the live policies: %v", err)
	}
	store, err := NewStore(f.db, live)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := NewTronExecutionStore(f.db, live, f.executions.tronResolver.(tronSweepKeyring))
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewTronSweepWorker(store, executions, f.worker.observation, f.worker.planning, f.broadcaster,
		TronSweepWorkerConfig{
			Owner: tronSweepFixtureOwner, LeaseDuration: 2 * time.Minute,
			PlanningPageSize: 50, NodeTimeout: 20 * time.Second, BroadcastTimeout: 15 * time.Second,
		})
	if err != nil {
		t.Fatal(err)
	}
	f.worker, f.store, f.executions = worker, store, executions
	return live
}

func switchNetwork(t *testing.T, db *gorm.DB, networkID uuid.UUID, enabled bool) ops.SweepSwitch {
	t.Helper()
	switched, err := ops.SetSweepSwitch(context.Background(), db, ops.SetSweepSwitchRequest{
		NetworkID: networkID, Enabled: enabled, Operator: "operator:console", Reason: "live pickup test",
	}, fixtureDefaults, ValidateEnteredPolicy)
	if err != nil {
		t.Fatalf("switch the network's auto sweep to %t: %v", enabled, err)
	}
	return switched
}

// Sends the reserved two-leg plan through: top-up, its landing and settlement, then the token leg and its settlement.
func (f *tronTRC20SweepFixture) finishReservedSweep(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	gasHash := f.broadcastNext(t, "gas_top_up")
	f.topUpLands(t, gasHash)
	if result := f.settle(t); !result.Settled || result.ItemSettled {
		t.Fatalf("the top-up settled as %+v", result)
	}
	if err := f.worker.ProcessNext(ctx); err != nil {
		t.Fatalf("sign and send the token leg: %v", err)
	}
	tokenHash := f.text(t, `
		SELECT intent.tx_hash
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_leg_executions AS execution ON execution.id = intent.evm_sweep_leg_execution_id
		 WHERE execution.blockchain_id = ? AND execution.kind = 'token_transfer'`, f.blockchainID)
	if tokenHash == "" || f.broadcaster.calls != 2 {
		t.Fatalf("%d transactions sent, want the top-up and the token transfer", f.broadcaster.calls)
	}
	f.advanceHead(t)
	f.confirm(t, tokenHash, f.deposit.Address(), f.depositRowID, trc20FixtureTokenCeilingSun)
	if err := f.worker.SettleNext(ctx); err != nil {
		t.Fatalf("settle the token leg: %v", err)
	}
	if held := f.scalar(t, `SELECT count(*) FROM evm_sweep_fee_reservations WHERE blockchain_id = ? AND status = 'active'`,
		f.blockchainID); held != 0 {
		t.Fatalf("%d fee holds still active after the sweep finished", held)
	}
	if settled := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE id = ? AND status = 'settled'`,
		f.itemID(t)); settled != 1 {
		t.Fatal("the token item never settled")
	}
}

// One process, no restart: the lane composes with nothing to sweep, a person turns auto sweep on, and the defaults
// written then are planned, held, signed, sent and settled by the same lane.
func TestADefaultWrittenWhileTheLaneRunsIsSweptWithoutARestart(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	switchNetwork(t, f.db, f.blockchainID, false)
	live := f.composeLive(t)
	ctx := context.Background()

	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("a tick on a network turned off: %v", err)
	}
	if keys := live.AssetKeys(f.blockchainID); len(keys) != 0 || f.scalar(t,
		`SELECT count(*) FROM evm_sweep_sessions WHERE blockchain_id = ?`, f.blockchainID) != 0 {
		t.Fatalf("a network turned off advertises %v or opened a session", keys)
	}

	if switched := switchNetwork(t, f.db, f.blockchainID, true); len(switched.NeedsMinimum) != 0 {
		t.Fatalf("turning on left %v without a minimum", switched.NeedsMinimum)
	}
	f.reserve(t)
	f.finishReservedSweep(t)
	if keys := live.AssetKeys(f.blockchainID); len(keys) != 2 {
		t.Fatalf("the running lane advertises %v, want the native and the token", keys)
	}
}

// A plan reserved before a person removed the token's policy, or turned the network off, still finishes; then no new
// session opens for what was stopped.
func TestLegsPlannedBeforeARemovalOrTheSwitchOffStillFinish(t *testing.T) {
	t.Parallel()
	for _, stop := range []string{"removal", "off"} {
		t.Run(stop, func(t *testing.T) {
			f := newTronTRC20SweepFixture(t)
			live := f.composeLive(t)
			ctx := context.Background()
			f.reserve(t)

			if stop == "removal" {
				if _, err := ops.RemoveSweepPolicy(ctx, f.db, ops.RemoveSweepPolicyRequest{
					ChainAssetID: f.tokenAsset, Operator: "operator:console", Reason: "stop the token",
				}); err != nil {
					t.Fatalf("remove the token's policy: %v", err)
				}
			} else {
				switchNetwork(t, f.db, f.blockchainID, false)
			}
			// Two ticks: the planner and the executor read what the person left.
			for tick := 0; tick < 2; tick++ {
				if err := f.worker.QueueSessions(ctx); err != nil {
					t.Fatalf("tick %d: %v", tick, err)
				}
			}
			if _, _, err := live.current().resolve(TronProfile.Namespace, tronSweepFixtureReference,
				TronProfile.tokenAssetKey(trc20SweepFixtureContract), models.AssetStandardTronTRC20,
				intPointer(6)); (err == nil) != (stop == "off") {
				t.Fatalf("after the %s the lane's own set resolves the token: %v", stop, err)
			}
			f.finishReservedSweep(t)

			for tick := 0; tick < 2; tick++ {
				if err := f.worker.QueueSessions(ctx); err != nil {
					t.Fatalf("tick %d after the sweep: %v", tick, err)
				}
			}
			open := f.scalar(t, `
				SELECT count(*) FROM evm_sweep_sessions
				 WHERE blockchain_id = ? AND completed_at IS NULL AND status IN ('queued', 'planning')
				   AND (chain_asset_id = ? OR ?)`, f.blockchainID, f.tokenAsset, stop == "off")
			if open != 0 {
				t.Fatalf("after the %s %d sessions opened for what the person stopped", stop, open)
			}
			if stop == "removal" && f.scalar(t, `SELECT count(*) FROM chain_sweep_policies WHERE chain_asset_id = ?`,
				f.tokenAsset) != 0 {
				t.Fatal("two ticks wrote the removed token's policy back")
			}
		})
	}
}

func intPointer(value int) *int { return &value }

// A person's new minimum is the next session's: above the wallet's balance, the token is skipped, not planned.
func TestAChangedMinimumIsTheNextSessionsWithoutARestart(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.composeLive(t)
	if _, err := ops.SetSweepPolicy(context.Background(), f.db, ops.SetSweepPolicyRequest{
		ChainAssetID: f.tokenAsset, MinimumSweepAmount: "1000", RetainAmount: "0",
		Operator: "operator:console", Reason: "only above 1000",
	}, ValidateEnteredPolicy); err != nil {
		t.Fatalf("set the token's minimum: %v", err)
	}
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	for planned := 0; planned < 2; planned++ {
		if err := f.worker.PlanNext(ctx); err != nil {
			t.Fatalf("plan round %d: %v", planned, err)
		}
	}
	for reserve := 0; reserve < 3; reserve++ {
		if err := f.worker.ReserveNext(ctx); err != nil {
			t.Fatalf("reserve round %d: %v", reserve, err)
		}
	}
	if legs := f.scalar(t, `SELECT count(*) FROM evm_sweep_erc20_plan_legs WHERE blockchain_id = ?`,
		f.blockchainID); legs != 0 {
		t.Fatalf("the token was planned (%d legs) under a minimum above its balance", legs)
	}
	if skipped := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE chain_asset_id = ? AND status = 'skipped' AND skip_reason_code = 'below_threshold'`,
		f.tokenAsset); skipped != 1 {
		t.Fatalf("%d token items skipped below the new minimum, want 1", skipped)
	}
}

// The merchant API asks the holder at each listing, so off shows within the tick that read it.
func TestTheMerchantAPIStopsAdvertisingSweepsWithinOneTickOfTheSwitch(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	live := f.composeLive(t)
	store, err := repositories.NewSQLExternalAPIStore(f.db, []uuid.UUID{f.blockchainID}, nil,
		[]repositories.RuntimeAssetCapability{{
			NetworkID: f.blockchainID, Standard: models.AssetStandardNative, AllowlistRevision: 1,
			DepositEnabled: true, SweepEnabled: true,
			SweepAssetKeys: func() []string { return live.AssetKeys(f.blockchainID) },
		}})
	if err != nil {
		t.Fatal(err)
	}
	native := func() bool {
		records, err := store.ListAssets(context.Background(), repositories.AssetListQuery{
			NetworkID: &f.blockchainID, Limit: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range records {
			if record.Standard == models.AssetStandardNative {
				return record.SweepEnabled
			}
		}
		t.Fatal("the native asset is not listed")
		return false
	}
	if !native() {
		t.Fatal("the native asset is not advertised as swept under its default")
	}
	switchNetwork(t, f.db, f.blockchainID, false)
	if !native() {
		t.Fatal("the listing moved before the lane's tick read the switch")
	}
	if err := f.worker.QueueSessions(context.Background()); err != nil {
		t.Fatal(err)
	}
	if native() {
		t.Fatal("one tick after the switch went off the merchant API still advertises sweeping")
	}
}

func TestLivePoliciesBindEachFamilyAndRefuseAnotherFamilysReference(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	unmatched := `does not match namespace "tron"`
	for _, c := range []struct {
		network PolicyNetwork
		refusal string
	}{
		{PolicyNetwork{BlockchainID: uuid.New(), Namespace: TronProfile.Namespace}, `"tron" requires a runtime reference`},
		{PolicyNetwork{BlockchainID: uuid.New(), Namespace: TronProfile.Namespace, Reference: "1"}, unmatched},
		{PolicyNetwork{BlockchainID: uuid.New(), Namespace: TronProfile.Namespace, Reference: "0x2B6653DC"}, unmatched},
		{PolicyNetwork{BlockchainID: uuid.New(), Namespace: TronProfile.Namespace, Reference: "0x2b6653d"}, unmatched},
		{PolicyNetwork{BlockchainID: uuid.New(), Namespace: EIP155Profile.Namespace}, "requires a positive chain ID"},
		{PolicyNetwork{BlockchainID: uuid.New(), Namespace: EIP155Profile.Namespace, ChainID: 1, Reference: "1"},
			"must not set a reference"},
		{PolicyNetwork{BlockchainID: uuid.New(), Namespace: "bip122", Reference: "000000000019d6689c085ae165831e93"},
			`"bip122" is not supported`},
		{PolicyNetwork{Namespace: TronProfile.Namespace, Reference: tronSweepFixtureReference}, "needs its id and namespace"},
		{PolicyNetwork{BlockchainID: uuid.New(), Reference: tronSweepFixtureReference}, "needs its id and namespace"},
	} {
		if _, err := NewLivePolicies(context.Background(), db, []PolicyNetwork{c.network}, nil); err == nil ||
			!strings.Contains(err.Error(), c.refusal) {
			t.Fatalf("network %+v: %v, want a refusal saying %s", c.network, err, c.refusal)
		}
	}

	f := newTronTRC20SweepFixture(t)
	live := f.composeLive(t)
	keys := live.AssetKeys(f.blockchainID)
	if len(keys) != 2 || keys[0] != "native" {
		t.Fatalf("the Tron network bound %v, want its native and its token by reference", keys)
	}
	if other := live.AssetKeys(uuid.New()); len(other) != 0 {
		t.Fatalf("a network the lane does not run names %v", other)
	}
}

// -race: ticks refresh the holder while every reader takes its own snapshot.
func TestTheLiveHolderIsReadWhileItIsReplaced(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	live := f.composeLive(t)
	var readers sync.WaitGroup
	for reader := 0; reader < 4; reader++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for read := 0; read < 200; read++ {
				_ = live.AssetKeys(f.blockchainID)
				_, _ = live.current().digests()
			}
		}()
	}
	for refresh := 0; refresh < 20; refresh++ {
		if err := live.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	readers.Wait()
}
