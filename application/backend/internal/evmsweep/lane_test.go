package evmsweep

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// stubSweepPlanningNode satisfies every read-only planning and observation
// boundary. It answers only the chain id, because the tests that use it are
// about wiring and SQL shape; a node call reaching further should be a loud
// failure rather than a plausible-looking zero.
type stubSweepPlanningNode struct{ chainID int64 }

var errStubSweepPlanningNode = errors.New("stub sweep planning node was called")

func (node *stubSweepPlanningNode) ChainID(context.Context) (*big.Int, error) {
	return big.NewInt(node.chainID), nil
}

func (node *stubSweepPlanningNode) BalanceAtCanonicalHash(
	context.Context, common.Address, common.Hash,
) (*big.Int, error) {
	return nil, errStubSweepPlanningNode
}

func (node *stubSweepPlanningNode) ERC20BalanceAtCanonicalHash(
	context.Context, common.Address, common.Address, common.Hash,
) (*big.Int, error) {
	return nil, errStubSweepPlanningNode
}

func (node *stubSweepPlanningNode) CanonicalHeaderAtHash(
	context.Context, common.Hash, int64,
) (int64, *big.Int, error) {
	return 0, nil, errStubSweepPlanningNode
}

func (node *stubSweepPlanningNode) CodeAtCanonicalHash(
	context.Context, common.Address, common.Hash,
) ([]byte, error) {
	return nil, errStubSweepPlanningNode
}

func (node *stubSweepPlanningNode) CallAtCanonicalHash(
	context.Context, ethereum.CallMsg, common.Hash,
) ([]byte, error) {
	return nil, errStubSweepPlanningNode
}

func (node *stubSweepPlanningNode) EstimateGasAtCanonicalHash(
	context.Context, ethereum.CallMsg, common.Hash,
) (uint64, error) {
	return 0, errStubSweepPlanningNode
}

func (node *stubSweepPlanningNode) SuggestGasPrice(context.Context) (*big.Int, error) {
	return nil, errStubSweepPlanningNode
}

func (node *stubSweepPlanningNode) SuggestGasTipCap(context.Context) (*big.Int, error) {
	return nil, errStubSweepPlanningNode
}

// refusingSourceSignerResolver stands in for custody in a wiring test. It
// refuses every request, so a test that accidentally reached signing fails loudly
// instead of signing with a key the fixture invented.
type refusingSourceSignerResolver struct{}

func (*refusingSourceSignerResolver) ResolveSourceSigner(
	context.Context, SourceSignerIdentity,
) (ResolvedSourceSigner, error) {
	return ResolvedSourceSigner{}, errStubSweepPlanningNode
}

func testSweepNetworkPolicy() evmoutbound.NetworkPolicy {
	return evmoutbound.NetworkPolicy{
		GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 10_000,
		FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 100_000,
		MaximumFeePerGasAtomic: big.NewInt(1_000),
		MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
	}
}

func testSweepPlanningViews(
	t *testing.T, blockchainID uuid.UUID, chainID int64, provider string,
) SweepPlanningViews {
	t.Helper()
	node := &stubSweepPlanningNode{chainID: chainID}
	policy := testSweepNetworkPolicy()
	nativeObservation, err := NewNativeObservationNetwork(
		blockchainID, chainID, provider, node)
	if err != nil {
		t.Fatal(err)
	}
	erc20Observation, err := NewERC20ObservationNetwork(
		blockchainID, chainID, provider, node)
	if err != nil {
		t.Fatal(err)
	}
	nativePlanning, err := NewNativePlanningNetwork(
		blockchainID, chainID, provider, node, policy,
		models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatal(err)
	}
	erc20Planning, err := NewERC20PlanningNetwork(
		blockchainID, chainID, provider, node, policy,
		models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatal(err)
	}
	return SweepPlanningViews{
		NativeObservation: nativeObservation,
		ERC20Observation:  erc20Observation,
		NativePlanning:    nativePlanning,
		ERC20Planning:     erc20Planning,
	}
}

// TestSweepWorkerRefusesPlanningViewsForAnotherNetwork is the guard that keeps a
// worker from observing one chain and pricing on another. A fee quoted at the
// wrong chain's gas prices is not a visible failure — it produces a plan that
// signs and broadcasts.
//
// Each view is corrupted ON ITS OWN. Swapping all four at once passes against a
// check that only looks at one of them, which is exactly how a fixture makes the
// right and the wrong answer coincide.
func TestSweepWorkerRefusesPlanningViewsForAnotherNetwork(t *testing.T) {
	blockchainID := uuid.New()
	const provider = "worker-test"
	// Same blockchain, different EIP-155 chain. A foreign blockchain id would be
	// caught by the identity comparison alone and would prove nothing about the
	// chain-id one.
	foreign := testSweepPlanningViews(t, blockchainID, 2, provider)

	for name, corrupt := range map[string]func(SweepPlanningViews) SweepPlanningViews{
		"native observation": func(views SweepPlanningViews) SweepPlanningViews {
			views.NativeObservation = foreign.NativeObservation
			return views
		},
		"erc20 observation": func(views SweepPlanningViews) SweepPlanningViews {
			views.ERC20Observation = foreign.ERC20Observation
			return views
		},
		"native planning": func(views SweepPlanningViews) SweepPlanningViews {
			views.NativePlanning = foreign.NativePlanning
			return views
		},
		"erc20 planning": func(views SweepPlanningViews) SweepPlanningViews {
			views.ERC20Planning = foreign.ERC20Planning
			return views
		},
	} {
		t.Run(name, func(t *testing.T) {
			views := corrupt(testSweepPlanningViews(t, blockchainID, 1, provider))
			if _, err := NewSweepWorkerNetwork(
				blockchainID, 1, provider,
				&fakeSweepWorkerNode{chainID: big.NewInt(1)}, views,
			); !errors.Is(err, ErrInvalidSweepWorker) {
				t.Fatalf("a foreign %s was accepted, error = %v", name, err)
			}
		})
	}

	// The untouched set must still be accepted, or every arm above passes for
	// the wrong reason.
	if _, err := NewSweepWorkerNetwork(
		blockchainID, 1, provider,
		&fakeSweepWorkerNode{chainID: big.NewInt(1)},
		testSweepPlanningViews(t, blockchainID, 1, provider),
	); err != nil {
		t.Fatalf("correctly bound views were refused: %v", err)
	}
}

// TestSweepLaneSelectorsParseAgainstTheLiveSchema runs the two raw selectors of
// the EVM lane's front half against the real schema.
//
// A misspelled column in either is not a compile error; it surfaces as 42703 the
// first time a real deposit exists. Worse, a selector that runs but matches
// nothing is indistinguishable from a lane with nothing to sweep, which is this
// codebase's most repeated defect — so both are exercised for "runs and returns
// nothing" against an empty schema rather than merely "does not error".
func TestSweepLaneSelectorsParseAgainstTheLiveSchema(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networks := []uuid.UUID{uuid.New()}

	candidates, err := sweepSessionCandidates(
		t.Context(), db, networks, evmSweepStandards)
	if err != nil {
		t.Fatalf("the session-candidate query does not run: %v", err)
	}
	if len(candidates) != 0 {
		t.Fatalf("an empty schema produced %d session candidates", len(candidates))
	}

	item, found, err := nextReservableSweepItem(
		t.Context(), db, networks, EIP155Profile.Namespace, evmSweepStandards,
		30*time.Second)
	if err != nil {
		t.Fatalf("the reservable-item query does not run: %v", err)
	}
	if found || item.ItemID != uuid.Nil {
		t.Fatalf("an empty schema produced item %s", item.ItemID)
	}

	// The third statement of the same tick. Its semantics are proved against
	// real sessions in internal/repositories; here it only has to be SQL the
	// live schema accepts, because a misspelled column would stop the lane
	// opening any session at all.
	store := &Store{db: db}
	completed, err := store.CompleteFinishedSessions(t.Context(), networks)
	if err != nil {
		t.Fatalf("the session-completion statement does not run: %v", err)
	}
	if completed != 0 {
		t.Fatalf("an empty schema completed %d sessions", completed)
	}
}

// TestSweepTaskConfigProjectsWorkerBoundsThatConstruct proves a worker built
// from the shipped defaults actually constructs and emits exactly the loops
// ValidateTasks expects.
//
// The four durations are related by three inequalities NewSweepWorker enforces
// silently — it returns one opaque ErrInvalidSweepWorker naming none of them —
// so a projection that violated any of them would refuse every start of the lane
// with an error that points nowhere.
func TestSweepTaskConfigProjectsWorkerBoundsThatConstruct(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	policies, err := NewPolicySet(nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(db, policies)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := NewExecutionStore(db, policies, &refusingSourceSignerResolver{})
	if err != nil {
		t.Fatal(err)
	}
	blockchainID := uuid.New()
	network, err := NewSweepWorkerNetwork(
		blockchainID, 1, "worker-test",
		&fakeSweepWorkerNode{chainID: big.NewInt(1)},
		testSweepPlanningViews(t, blockchainID, 1, "worker-test"),
	)
	if err != nil {
		t.Fatal(err)
	}
	config := SweepTaskConfig{
		Owner: "evm-sweep-test", LeaseDuration: 2 * time.Minute,
		PlanningPageSize: 250, PollInterval: 30 * time.Second,
	}
	worker, err := NewSweepWorker(
		executions, store, config.WorkerConfig(), []SweepWorkerNetwork{network},
	)
	if err != nil {
		t.Fatalf("the shipped defaults do not construct a sweep worker: %v", err)
	}

	emitted := worker.Tasks(config)
	// Pinned literally, in order. Task names are the scheduler's identity and
	// appear in task_health rows and readiness; renaming one silently retires a
	// loop, and TaskNames is derived from Tasks so it cannot catch that itself.
	names := []string{
		"canonical-evm-sweep-session", "canonical-evm-sweep-planning",
		"canonical-evm-sweep-reserve", "canonical-evm-sweep-broadcast",
		"canonical-evm-sweep-settlement", "canonical-evm-sweep-recovery",
		"canonical-evm-sweep-reconciliation", "canonical-evm-sweep-reorg-escalation",
		"canonical-evm-sweep-unpreparable",
	}
	if derived := worker.TaskNames(config); len(derived) != len(emitted) {
		t.Fatalf("TaskNames derived %d names from %d tasks", len(derived), len(emitted))
	}
	if len(emitted) != len(names) {
		t.Fatalf("emitted %d tasks, want %d", len(emitted), len(names))
	}
	for index, task := range emitted {
		if task.Name != names[index] {
			t.Fatalf("task %d = %q, want %q", index, task.Name, names[index])
		}
		if task.Do == nil {
			t.Fatalf("task %q has no work function", task.Name)
		}
		if task.CycleDelay == nil || *task.CycleDelay <= 0 {
			t.Fatalf("task %q has no positive cycle delay", task.Name)
		}
	}
}

// sharedUnitPlanningStore hands the back-half unit tests the planning store
// NewSweepWorker now requires.
//
// The requirement is not ceremony: a worker without one can only claim work that
// nothing creates. These tests drive the back half against a fake execution
// store and never reach a planning query, so the handle is deliberately not
// connected — a query that did reach it panics loudly instead of quietly reading
// an empty schema and passing.
func sharedUnitPlanningStore(t *testing.T) *Store {
	t.Helper()
	return &Store{db: &gorm.DB{}}
}
