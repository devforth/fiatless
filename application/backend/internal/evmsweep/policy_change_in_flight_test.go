package evmsweep

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A restart composes the lane from the policy rows the console wrote: same database, keys, node and broadcaster.
func restartTronLane(t *testing.T, f *tronTRC20SweepFixture, policies []AssetPolicy) *TronSweepWorker {
	t.Helper()
	set, err := NewPolicySet(policies)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(f.db, set)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := NewTronExecutionStore(f.db, set, f.executions.tronResolver.(tronSweepKeyring))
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
	return worker
}

func tronFixturePolicies(tokenRetain string) []AssetPolicy {
	return []AssetPolicy{
		{Namespace: TronProfile.Namespace, Reference: tronSweepFixtureReference,
			AssetKey: "native", MinimumSweepAmount: "0.000001", RetainAmount: "0"},
		{Namespace: TronProfile.Namespace, Reference: tronSweepFixtureReference,
			AssetKey: TronProfile.tokenAssetKey(trc20SweepFixtureContract), MinimumSweepAmount: "1",
			RetainAmount: tokenRetain},
	}
}

// Its top-up's TRX already sits on the deposit wallet; the token leg must still run after the restart.
func sweepTronTopUpThenRestart(t *testing.T, policies []AssetPolicy) (*tronTRC20SweepFixture, *TronSweepWorker) {
	t.Helper()
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	gasHash := f.broadcastNext(t, "gas_top_up")
	f.topUpLands(t, gasHash)
	if result := f.settle(t); !result.Settled || result.ItemSettled {
		t.Fatalf("the top-up settled as %+v", result)
	}
	return f, restartTronLane(t, f, policies)
}

// The plan's amounts and fee hold were fixed at reservation; a changed policy applies from the next session.
func TestAPolicyChangeDoesNotStrandAnInFlightTronSweep(t *testing.T) {
	for _, retain := range []string{"1", "0"} {
		t.Run("token retain "+retain, func(t *testing.T) {
			f, worker := sweepTronTopUpThenRestart(t, tronFixturePolicies(retain))
			ctx := context.Background()
			first := f.text(t, `SELECT session_id::text FROM evm_sweep_items WHERE id = ?`, f.itemID(t))

			if err := worker.ProcessNext(ctx); err != nil {
				t.Fatalf("the restarted lane could not sign the reserved token leg: %v", err)
			}
			if f.broadcaster.calls != 2 {
				t.Fatalf("%d transactions sent, want the top-up and the token transfer", f.broadcaster.calls)
			}
			tokenHash := f.text(t, `
				SELECT intent.tx_hash
				  FROM evm_sweep_signed_transaction_intents AS intent
				  JOIN evm_sweep_leg_executions AS execution
				    ON execution.id = intent.evm_sweep_leg_execution_id
				 WHERE execution.blockchain_id = ? AND execution.kind = 'token_transfer'`, f.blockchainID)
			f.advanceHead(t)
			f.confirm(t, tokenHash, f.deposit.Address(), f.depositRowID, trc20FixtureTokenCeilingSun)
			if err := worker.SettleNext(ctx); err != nil {
				t.Fatalf("settle the token leg: %v", err)
			}
			if got := f.scalar(t, `
				SELECT count(*) FROM evm_sweep_fee_reservations
				 WHERE blockchain_id = ? AND status = 'active'`, f.blockchainID); got != 0 {
				t.Fatalf("%d fee holds still active after the reserved plan finished", got)
			}

			if err := worker.QueueSessions(ctx); err != nil {
				t.Fatalf("queue sessions after the sweep finished: %v", err)
			}
			if got := f.scalar(t, `
				SELECT count(*) FROM evm_sweep_sessions WHERE id = ? AND completed_at IS NOT NULL`, first); got != 1 {
				t.Fatal("the finished session never completed, so no later session opens")
			}
			if got := f.scalar(t, `
				SELECT count(*) FROM evm_sweep_sessions
				 WHERE blockchain_id = ? AND chain_asset_id = ? AND completed_at IS NULL`,
				f.blockchainID, f.tokenAsset); got != 1 {
				t.Fatalf("%d open token sessions after the restart, want the next one", got)
			}
		})
	}
}

// Candidates are the assets this replica holds a policy for; one it cannot resolve must not head the queue.
func TestAReplicaWithoutTheAssetsPolicyLeavesItsReservedPlanAlone(t *testing.T) {
	f, worker := sweepTronTopUpThenRestart(t, tronFixturePolicies("0")[:1])
	ctx := context.Background()

	if _, err := worker.executions.ClaimPreparation(
		ctx, tronSweepFixtureOwner, time.Minute, []uuid.UUID{f.blockchainID},
	); !errors.Is(err, ErrNoPreparation) {
		t.Fatalf("a replica with no token policy claimed %v, want %v", err, ErrNoPreparation)
	}
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("a replica with no token policy failed its tick: %v", err)
	}
	if f.broadcaster.calls != 1 {
		t.Fatalf("%d transactions sent by a replica with no token policy, want only the top-up", f.broadcaster.calls)
	}
}

// What the console's sweep door writes; a lane reads it when it next starts.
func setConsolePolicy(t *testing.T, db *gorm.DB, blockchainID, assetID uuid.UUID, minimum, retain string) {
	t.Helper()
	testutil.MustExec(t, db, `
		INSERT INTO chain_sweep_policies (
			chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount, created_by, change_reason
		) VALUES (?, ?, CAST(? AS numeric), CAST(? AS numeric), 'policy-test', 'set from the console')
		ON CONFLICT (chain_asset_id) DO UPDATE
		   SET minimum_sweep_amount = EXCLUDED.minimum_sweep_amount, retain_amount = EXCLUDED.retain_amount`,
		assetID, blockchainID, minimum, retain)
}

// Without the asset's policy a replica cannot tell an old policy from a new one, so it leaves the session alone.
func TestAReplicaWithoutTheAssetsPolicyLeavesItsSessionAlone(t *testing.T) {
	f := newTronTRC20SweepFixture(t)
	ctx := context.Background()
	for _, policy := range []struct {
		asset           uuid.UUID
		minimum, retain string
	}{{f.nativeAsset, "0.000001", "0"}, {f.tokenAsset, "1", "0"}} {
		setConsolePolicy(t, f.db, f.blockchainID, policy.asset, policy.minimum, policy.retain)
	}
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	nativeOnly := restartTronLane(t, f, tronFixturePolicies("0")[:1])
	for tick := 0; tick < 3; tick++ {
		if err := nativeOnly.PlanNext(ctx); err != nil {
			t.Fatalf("plan with the native policy only: %v", err)
		}
	}
	sessionStatus := func(asset uuid.UUID) string {
		return f.text(t, `SELECT status FROM evm_sweep_sessions WHERE blockchain_id = ? AND chain_asset_id = ?`,
			f.blockchainID, asset)
	}
	if got := sessionStatus(f.nativeAsset); got != "planned" {
		t.Fatalf("the native session is %s, want planned: the replica never ran its planning claim", got)
	}
	if got := sessionStatus(f.tokenAsset); got != "queued" {
		t.Fatalf("a replica with no token policy left the token session %s, want it queued for one that has it", got)
	}
}

func restartXRPLLane(t *testing.T, f *xrplSweepFixture, retain string) *XRPLSweepWorker {
	t.Helper()
	changed, err := NewPolicySet([]AssetPolicy{{
		Namespace: XRPLProfile.Namespace, Reference: xrplSweepFixtureReference, AssetKey: "native",
		MinimumSweepAmount: "0.000001", RetainAmount: retain, ReferenceMaxBlockGap: 30,
	}})
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(f.db, changed)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := NewXRPLExecutionStore(f.db, changed, f.resolver)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewXRPLSweepWorker(store, executions, f.observation, f.planning, f.broadcaster,
		XRPLSweepWorkerConfig{
			Owner: xrplSweepFixtureOwner, LeaseDuration: 2 * time.Minute,
			PlanningPageSize: 50, NodeTimeout: 5 * time.Second, BroadcastTimeout: time.Second,
		})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

// The console's 0.6 XRP as numeric::text renders a value written with its scale.
const consoleRetainXRP = "0.600000"

// The next session's plan retains the reserve plus the policy's amount.
func requireNextXRPSessionRetains(t *testing.T, f *xrplSweepFixture, first string, policyDrops int64) {
	t.Helper()
	if got := f.scalar(t, `
		SELECT plan.retain_amount_atomic::bigint
		  FROM evm_sweep_native_plans AS plan
		  JOIN evm_sweep_items AS item ON item.id = plan.evm_sweep_item_id
		 WHERE item.blockchain_id = ? AND item.session_id <> ?`, f.blockchainID, first); got != xrplSweepReserveDrops+policyDrops {
		t.Fatalf("the next session retains %d drops, want %d", got, xrplSweepReserveDrops+policyDrops)
	}
}

// A planned session's items cannot be reserved under a changed policy: charged, they leave, and the next session
// applies it.
func TestAfterAPolicyChangeTheNextXRPSessionAppliesIt(t *testing.T) {
	f := newXRPLSweepFixture(t)
	f.enrol(t)
	first := f.sessionID.String()
	setConsolePolicy(t, f.db, f.blockchainID, f.nativeAsset, "0.000001", consoleRetainXRP)
	worker := restartXRPLLane(t, f, "0.6")
	ctx := context.Background()

	maxAttempts := f.scalar(t, `SELECT max_attempts FROM evm_sweep_items WHERE id = ?`, f.itemID)
	for attempt := int64(1); attempt <= maxAttempts; attempt++ {
		if err := worker.ReserveNext(ctx); !errors.Is(err, ErrPolicyUnavailable) {
			t.Fatalf("attempt %d under the changed policy returned %v, want %v", attempt, err, ErrPolicyUnavailable)
		}
		retryItemNow(t, f.consolidationCore, f.itemID, worker.nodeTimeout)
	}
	if got := readChargedItem(t, f.consolidationCore, f.itemID); got.SkipReason != sweepItemMaxAttemptsReason {
		t.Fatalf("the old session's item is %s/%q, want it gone as %q", got.Status, got.SkipReason,
			sweepItemMaxAttemptsReason)
	}
	for tick := 0; tick < 3; tick++ {
		if err := worker.QueueSessions(ctx); err != nil {
			t.Fatal(err)
		}
		if err := worker.PlanNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_sessions WHERE id = ? AND completed_at IS NOT NULL`,
		first); got != 1 {
		t.Fatal("the old session never completed")
	}
	if err := worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve under the new policy: %v", err)
	}
	requireNextXRPSessionRetains(t, f, first, 600_000)
}

// A queued or planning session of the replaced policy holds no fee and no replica plans it again: it fails, and the
// next session applies the console's policy.
func TestAnUnplannedSessionOfAReplacedPolicyGivesWayToTheNext(t *testing.T) {
	for _, state := range []string{"queued", "planning"} {
		t.Run(state, func(t *testing.T) {
			f := newXRPLSweepFixture(t)
			ctx := context.Background()
			if err := f.worker.QueueSessions(ctx); err != nil {
				t.Fatal(err)
			}
			first := f.text(t, `SELECT id::text FROM evm_sweep_sessions WHERE blockchain_id = ?`, f.blockchainID)
			if state == "planning" {
				lease, err := f.store.ClaimPlanningForNetworks(ctx, "stopped-planner", 2*time.Second, f.worker.networkIDs)
				if err != nil || lease == nil {
					t.Fatalf("claim planning under the old policy: %v %v", lease, err)
				}
			}
			setConsolePolicy(t, f.db, f.blockchainID, f.nativeAsset, "0.000001", consoleRetainXRP)
			worker := restartXRPLLane(t, f, "0.6")

			if state == "planning" {
				if err := worker.PlanNext(ctx); err != nil {
					t.Fatal(err)
				}
				// Its planner may still be alive: only an expired lease ends it.
				if got := f.text(t, `SELECT status FROM evm_sweep_sessions WHERE id = ?`, first); got != "planning" {
					t.Fatalf("a session under a live planning lease is %s, want it left alone", got)
				}
				f.scalar(t, `SELECT count(*) FROM (
					SELECT pg_sleep(GREATEST(EXTRACT(EPOCH FROM lease_expires_at - clock_timestamp()) + 0.05, 0))
					  FROM evm_sweep_sessions WHERE id = ?) AS waited`, first)
			}
			// As the role the lane connects with: it reads the console's row and fails the session.
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				store, err := NewStore(runtime, worker.store.policies)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.ClaimPlanningForNetworks(ctx, "restarted-planner", time.Minute,
					worker.networkIDs); !errors.Is(err, ErrNoPlanningSession) {
					t.Fatalf("the restarted planner's claim returned %v, want %v", err, ErrNoPlanningSession)
				}
			})
			if got := f.text(t, `SELECT status || '/' || COALESCE(failure_code, '')
				FROM evm_sweep_sessions WHERE id = ?`, first); got != "failed/"+planningPolicyDriftCode {
				t.Fatalf("the old %s session is %s, want failed/%s", state, got, planningPolicyDriftCode)
			}
			for tick := 0; tick < 3; tick++ {
				if err := worker.QueueSessions(ctx); err != nil {
					t.Fatal(err)
				}
				if err := worker.PlanNext(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := worker.ReserveNext(ctx); err != nil {
				t.Fatalf("reserve under the new policy: %v", err)
			}
			requireNextXRPSessionRetains(t, f, first, 600_000)
		})
	}
}

// The console's change applies at restart: until then the running lane plans its own sessions as before.
func TestALaneNotYetRestartedKeepsPlanningUnderItsPolicy(t *testing.T) {
	f := newXRPLSweepFixture(t)
	setConsolePolicy(t, f.db, f.blockchainID, f.nativeAsset, "0.000001", consoleRetainXRP)
	f.enrol(t)
	if got := f.text(t, `SELECT status FROM evm_sweep_sessions WHERE id = ?`, f.sessionID); got != "planned" {
		t.Fatalf("the running lane's own session is %s, want planned", got)
	}
}

// A replica still on the old policy must not fail the session a restarted replica plans with the console's policy.
func TestAReplicaOnTheOldPolicyLeavesTheCurrentPolicysSessionAlone(t *testing.T) {
	f := newXRPLSweepFixture(t)
	ctx := context.Background()
	setConsolePolicy(t, f.db, f.blockchainID, f.nativeAsset, "0.000001", consoleRetainXRP)
	restarted := restartXRPLLane(t, f, "0.6")
	if err := restarted.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	current := f.text(t, `SELECT id::text FROM evm_sweep_sessions WHERE blockchain_id = ?`, f.blockchainID)
	for tick := 0; tick < 3; tick++ {
		if err := f.worker.PlanNext(ctx); err != nil {
			t.Fatalf("plan on the old policy: %v", err)
		}
	}
	if got := f.text(t, `SELECT status FROM evm_sweep_sessions WHERE id = ?`, current); got != "queued" {
		t.Fatalf("the old replica left the current policy's session %s, want it queued", got)
	}
	if err := restarted.PlanNext(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.text(t, `SELECT status FROM evm_sweep_sessions WHERE id = ?`, current); got != "planned" {
		t.Fatalf("the restarted replica left its session %s, want planned", got)
	}
}
