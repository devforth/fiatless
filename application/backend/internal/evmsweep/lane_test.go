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

// stubSweepPlanningNode answers only the chain id; any other call fails loudly instead of returning zero.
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

// Each view is corrupted on its own: swapping all four at once passes a check that looks at only one.
func TestSweepWorkerRefusesPlanningViewsForAnotherNetwork(t *testing.T) {
	t.Parallel()
	blockchainID := uuid.New()
	const provider = "worker-test"
	// Same blockchain, different chain id: a foreign blockchain id would trip the identity check alone.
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
		// A native leg holding the L1 fee beside a token leg that does not would under-fund the top-up.
		"one planner on OP-stack": func(views SweepPlanningViews) SweepPlanningViews {
			views.NativePlanning = views.NativePlanning.OnOPStack()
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

	// The untouched set must be accepted, or every arm above passes for the wrong reason.
	if _, err := NewSweepWorkerNetwork(
		blockchainID, 1, provider,
		&fakeSweepWorkerNode{chainID: big.NewInt(1)},
		testSweepPlanningViews(t, blockchainID, 1, provider),
	); err != nil {
		t.Fatalf("correctly bound views were refused: %v", err)
	}
}

// A misspelled column is not a compile error: run both selectors against the empty live schema.
func TestSweepLaneSelectorsParseAgainstTheLiveSchema(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	networks := []uuid.UUID{uuid.New()}

	candidates, err := sweepSessionCandidates(
		t.Context(), db, networks, evmSweepStandards, balanceSkipQuietPeriod, false)
	if err != nil {
		t.Fatalf("the session-candidate query does not run: %v", err)
	}
	if len(candidates) != 0 {
		t.Fatalf("an empty schema produced %d session candidates", len(candidates))
	}

	item, found, err := nextReservableSweepItem(
		t.Context(), db, networks, EIP155Profile.Namespace, evmSweepStandards,
		30*time.Second, nil)
	if err != nil {
		t.Fatalf("the reservable-item query does not run: %v", err)
	}
	if found || item.ItemID != uuid.Nil {
		t.Fatalf("an empty schema produced item %s", item.ItemID)
	}

	// CompleteFinishedSessions' semantics are tested in internal/repositories; here it only has to parse.
	store := &Store{db: db}
	completed, err := store.CompleteFinishedSessions(t.Context(), networks)
	if err != nil {
		t.Fatalf("the session-completion statement does not run: %v", err)
	}
	if completed != 0 {
		t.Fatalf("an empty schema completed %d sessions", completed)
	}
}

// NewSweepWorker refuses bad duration bounds with one opaque error, so the shipped defaults must construct.
func TestSweepTaskConfigProjectsWorkerBoundsThatConstruct(t *testing.T) {
	t.Parallel()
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
	// Pinned literally: renaming a task silently retires a loop, and TaskNames derives from Tasks.
	names := []string{
		"canonical-evm-sweep-session", "canonical-evm-sweep-planning",
		"canonical-evm-sweep-reserve", "canonical-evm-sweep-broadcast",
		"canonical-evm-sweep-settlement", "canonical-evm-sweep-recovery",
		"canonical-evm-sweep-reconciliation", "canonical-evm-sweep-unpreparable",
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

// sharedUnitPlanningStore is deliberately unconnected: a planning query from these tests panics.
func sharedUnitPlanningStore(t *testing.T) *Store {
	t.Helper()
	return &Store{db: &gorm.DB{}}
}
