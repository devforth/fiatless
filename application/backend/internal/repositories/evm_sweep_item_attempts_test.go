package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// errUnobservableSweepNode is what a node that can never answer for this item
// looks like from the lane's side. It is returned from the very first call the
// observation makes, which is the shape of every permanent observation failure:
// a corrupt confirmed projection, a token contract that reverts balanceOf, a
// provider that refuses one address.
var errUnobservableSweepNode = errors.New("sweep fixture node refuses every read")

// unobservableSweepNode satisfies every read-only boundary a sweep worker binds
// and fails all of them. Only ChainID is ever reached in this fixture; the rest
// exist because the interfaces are what NewSweepWorkerNetwork requires, and a
// worker that could not be constructed would prove nothing about the lane.
type unobservableSweepNode struct{ calls int }

func (node *unobservableSweepNode) ChainID(context.Context) (*big.Int, error) {
	node.calls++
	return nil, errUnobservableSweepNode
}

func (node *unobservableSweepNode) BalanceAtCanonicalHash(
	context.Context, common.Address, common.Hash,
) (*big.Int, error) {
	return nil, errUnobservableSweepNode
}

func (node *unobservableSweepNode) ERC20BalanceAtCanonicalHash(
	context.Context, common.Address, common.Address, common.Hash,
) (*big.Int, error) {
	return nil, errUnobservableSweepNode
}

func (node *unobservableSweepNode) CanonicalHeaderAtHash(
	context.Context, common.Hash, int64,
) (int64, *big.Int, error) {
	return 0, nil, errUnobservableSweepNode
}

func (node *unobservableSweepNode) CodeAtCanonicalHash(
	context.Context, common.Address, common.Hash,
) ([]byte, error) {
	return nil, errUnobservableSweepNode
}

func (node *unobservableSweepNode) CallAtCanonicalHash(
	context.Context, ethereum.CallMsg, common.Hash,
) ([]byte, error) {
	return nil, errUnobservableSweepNode
}

func (node *unobservableSweepNode) EstimateGasAtCanonicalHash(
	context.Context, ethereum.CallMsg, common.Hash,
) (uint64, error) {
	return 0, errUnobservableSweepNode
}

func (node *unobservableSweepNode) SuggestGasPrice(context.Context) (*big.Int, error) {
	return nil, errUnobservableSweepNode
}

func (node *unobservableSweepNode) SuggestGasTipCap(context.Context) (*big.Int, error) {
	return nil, errUnobservableSweepNode
}

func (node *unobservableSweepNode) HeaderByNumber(
	context.Context, *big.Int,
) (*types.Header, error) {
	return nil, errUnobservableSweepNode
}

func (node *unobservableSweepNode) PendingNonceAt(
	context.Context, common.Address,
) (uint64, error) {
	return 0, errUnobservableSweepNode
}

func (node *unobservableSweepNode) TransactionByHash(
	context.Context, common.Hash,
) (*types.Transaction, bool, error) {
	return nil, false, errUnobservableSweepNode
}

func (node *unobservableSweepNode) SendRawTransaction(
	context.Context, []byte,
) (common.Hash, error) {
	return common.Hash{}, errUnobservableSweepNode
}

// sweepFixtureNode is every read-only boundary one composed sweep worker binds.
// A fixture supplies one object for all of them so a test can decide, per method,
// which reads succeed.
type sweepFixtureNode interface {
	evmsweep.SweepWorkerNode
	evmsweep.NativeBalanceRPC
	evmsweep.ERC20BalanceRPC
	evmsweep.NativePlanningRPC
	evmsweep.ERC20PlanningRPC
}

// newSweepWorkerOverNode builds the real SweepWorker over a real database and
// one caller-supplied node, so a test drives the production tick rather than an
// injected stand-in.
func newSweepWorkerOverNode(
	t *testing.T,
	db *gorm.DB,
	asset outboundAssetFixture,
	node sweepFixtureNode,
	resolver evmsweep.SourceSignerResolver,
) *evmsweep.SweepWorker {
	t.Helper()
	fixture := nativeObservationFixture{db: db, asset: asset}
	policies := sweepPolicySet(t, fixture.asset)
	planning, err := evmsweep.NewStore(fixture.db, policies)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := evmsweep.NewExecutionStore(fixture.db, policies, resolver)
	if err != nil {
		t.Fatal(err)
	}
	feePolicy := evmoutbound.NetworkPolicy{
		GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 10_000,
		FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 100_000,
		MaximumFeePerGasAtomic: big.NewInt(1_000),
		MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
	}
	nativeObservation, err := evmsweep.NewNativeObservationNetwork(
		fixture.asset.BlockchainID, 8453, "unobservable-rpc", node)
	if err != nil {
		t.Fatal(err)
	}
	erc20Observation, err := evmsweep.NewERC20ObservationNetwork(
		fixture.asset.BlockchainID, 8453, "unobservable-rpc", node)
	if err != nil {
		t.Fatal(err)
	}
	nativePlanning, err := evmsweep.NewNativePlanningNetwork(
		fixture.asset.BlockchainID, 8453, "unobservable-rpc", node, feePolicy,
		models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatal(err)
	}
	erc20Planning, err := evmsweep.NewERC20PlanningNetwork(
		fixture.asset.BlockchainID, 8453, "unobservable-rpc", node, feePolicy,
		models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatal(err)
	}
	network, err := evmsweep.NewSweepWorkerNetwork(
		fixture.asset.BlockchainID, 8453, "unobservable-rpc", node,
		evmsweep.SweepPlanningViews{
			NativeObservation: nativeObservation,
			ERC20Observation:  erc20Observation,
			NativePlanning:    nativePlanning,
			ERC20Planning:     erc20Planning,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := evmsweep.NewSweepWorker(
		executions, planning,
		evmsweep.SweepWorkerConfig{
			Owner: "attempt-bound-worker", LeaseDuration: time.Minute,
			ObservationTimeout: 5 * time.Second, BroadcastTimeout: 5 * time.Second,
			// Zero so the fixture is not a sleep. intervalLiteral clamps it to one
			// microsecond, so the durable backoff is still exercised.
			RetryDelay: 0, PlanningPageSize: 100,
		},
		[]evmsweep.SweepWorkerNetwork{network},
	)
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

// TestEVMSweepUnobservableItemLeavesTheLaneAfterBoundedAttempts is the terminal
// failure fixture.
//
// Nothing durable was ever written for a FAILED observation — the row exists
// only on success — so an item nothing can observe stayed 'queued' forever. That
// is not one stuck wallet: migration 61 refuses to close a session that still
// has a queued item, and uq_evm_sweep_sessions_active_asset admits one open
// session per asset, so a single unobservable address stopped that asset being
// swept at all, for every other wallet too, with the lane still ticking and
// still reporting success.
//
// The bound is what ends it. The last attempt takes the item out of the lane
// with a reason code, the round can then close, and the next round re-enrols the
// same wallet with a fresh budget — so an outage costs a round, not the lane.
func TestEVMSweepUnobservableItemLeavesTheLaneAfterBoundedAttempts(t *testing.T) {
	fixture := newNativeObservationFixture(t, "1")
	node := &unobservableSweepNode{}
	worker := newSweepWorkerOverNode(
		t, fixture.db, fixture.asset, node, &preparationResolver{},
	)

	var maxAttempts int64
	if err := fixture.db.Raw(
		`SELECT max_attempts FROM evm_sweep_items WHERE id = ?`, fixture.item.ID,
	).Scan(&maxAttempts).Error; err != nil {
		t.Fatal(err)
	}
	if maxAttempts <= 0 {
		t.Fatal("the item carries no attempt budget at all")
	}

	for attempt := int64(1); attempt <= maxAttempts; attempt++ {
		if err := worker.ReserveNext(context.Background()); err == nil {
			t.Fatalf("attempt %d over an unobservable node reported success", attempt)
		}
		var charged struct {
			AttemptCount int64  `gorm:"column:attempt_count"`
			Status       string `gorm:"column:status"`
			FailureCode  string `gorm:"column:failure_code"`
		}
		if err := fixture.db.Raw(`
			SELECT attempt_count, status, COALESCE(failure_code, '') AS failure_code
			  FROM evm_sweep_items WHERE id = ?
		`, fixture.item.ID).Scan(&charged).Error; err != nil {
			t.Fatal(err)
		}
		if charged.AttemptCount != attempt {
			t.Fatalf("after %d failed ticks the item records %d attempts — a failure "+
				"that leaves no durable trace is retried forever",
				attempt, charged.AttemptCount)
		}
		if charged.FailureCode == "" {
			t.Fatal("a charged attempt recorded no diagnosis")
		}
		wantStatus := string(models.EVMSweepItemStatusQueued)
		if attempt == maxAttempts {
			wantStatus = string(models.EVMSweepItemStatusSkipped)
		}
		if charged.Status != wantStatus {
			t.Fatalf("after attempt %d/%d the item is %s, want %s",
				attempt, maxAttempts, charged.Status, wantStatus)
		}
	}

	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE id = ? AND status = 'skipped'
		   AND skip_reason_code = 'reservation_attempts_exhausted'
	`, fixture.item.ID); got != 1 {
		t.Fatal("the exhausted item did not leave the lane with a reason an operator can read")
	}

	// The poison item is no longer selectable, so a further tick finds no work at
	// all rather than burning another node call on it.
	callsBefore := node.calls
	if err := worker.ReserveNext(context.Background()); err != nil {
		t.Fatalf("a tick after exhaustion returned %v, want no work", err)
	}
	if node.calls != callsBefore {
		t.Fatal("the exhausted item was picked again")
	}

	// And the round can now close, which is the property the stall destroyed.
	store, err := evmsweep.NewStore(fixture.db, sweepPolicySet(t, fixture.asset))
	if err != nil {
		t.Fatal(err)
	}
	completed, err := store.CompleteFinishedSessions(
		context.Background(), []uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil || completed != 1 {
		t.Fatalf("completed %d sessions after the item left the lane (err=%v), want 1",
			completed, err)
	}
}

// TestEVMSweepReorgEscalationIsScheduledAndRuns is the wiring proof for the
// stale-reorg parking loop.
//
// ParkStaleReorgCases had no scheduled caller at all. Every canonical reorg case
// whose transaction never reappeared sat 'open' forever with the swept accounts
// frozen behind it, and the only thing that would ever have noticed was somebody
// running a query by hand — a safety property with no clock is not a safety
// property.
//
// TestEVMSweepReorgParksCaseThatNeverReappears proves the escalation itself.
// This proves it is reachable from the lane's own task list and that the task
// actually queries, rather than being a name with a function nothing calls.
func TestEVMSweepReorgEscalationIsScheduledAndRuns(t *testing.T) {
	fixture := newNativeObservationFixture(t, "1")
	worker := newSweepWorkerOverNode(
		t, fixture.db, fixture.asset, &unobservableSweepNode{}, &preparationResolver{},
	)

	tasks := worker.Tasks(evmsweep.SweepTaskConfig{
		Owner: "reorg-escalation-worker", LeaseDuration: 2 * time.Minute,
		PlanningPageSize: 100, PollInterval: 30 * time.Second,
	})
	var scheduled func(context.Context) error
	for _, task := range tasks {
		if task.Name == "canonical-evm-sweep-reorg-escalation" {
			scheduled = task.Do
		}
	}
	if scheduled == nil {
		t.Fatalf("the lane schedules no reorg escalation loop: %d tasks emitted",
			len(tasks))
	}
	// It runs against the real database and finds nothing to park, which is the
	// ordinary state. A wiring error — a nil store, the wrong network scope, a
	// query against a column that does not exist — surfaces here as an error.
	if err := scheduled(context.Background()); err != nil {
		t.Fatalf("the scheduled reorg escalation loop failed: %v", err)
	}
}
