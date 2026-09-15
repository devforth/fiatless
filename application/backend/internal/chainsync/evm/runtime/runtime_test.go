package runtime_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	chainevm "fiatless/internal/chainsync/evm"
	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/historybackfill"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
	"fiatless/pkg/services/etherscan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

type fakeNode struct {
	mu sync.Mutex

	chainID          *big.Int
	chainIDErr       error
	blockNumber      uint64
	blockNumberErr   error
	headers          map[string]*types.Header
	headerErrors     map[string]error
	blocks           map[uint64]*types.Block
	blockErrors      map[uint64]error
	receipts         map[common.Hash]*types.Receipt
	chainIDCalls     int
	blockNumberCalls int
	headerCalls      map[string]int
	blockCalls       int
	receiptCalls     int
}

const testMaxReorgDepth = uint64(8)

func newFakeNode(chainID int64, blockNumber uint64) *fakeNode {
	headers := make(map[string]*types.Header, blockNumber+1)
	baseTime := uint64(time.Now().UTC().Add(-time.Duration(blockNumber+1) * time.Second).Unix())
	parentHash := common.Hash{}
	for position := uint64(0); position <= blockNumber; position++ {
		header := &types.Header{
			ParentHash: parentHash,
			Number:     new(big.Int).SetUint64(position),
			GasLimit:   30_000_000,
			Time:       baseTime + position,
			Extra:      []byte(fmt.Sprintf("fiatless-runtime-test-%d", position)),
		}
		headers[strconv.FormatUint(position, 10)] = header
		parentHash = header.Hash()
	}
	return &fakeNode{
		chainID: big.NewInt(chainID), blockNumber: blockNumber,
		headers:      headers,
		headerErrors: make(map[string]error), blocks: make(map[uint64]*types.Block),
		blockErrors: make(map[uint64]error), headerCalls: make(map[string]int),
	}
}

func (n *fakeNode) ChainID(ctx context.Context) (*big.Int, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.chainIDCalls++
	if n.chainIDErr != nil {
		return nil, n.chainIDErr
	}
	if n.chainID == nil {
		return nil, nil
	}
	return new(big.Int).Set(n.chainID), nil
}

func (n *fakeNode) BlockNumber(ctx context.Context) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.blockNumberCalls++
	return n.blockNumber, n.blockNumberErr
}

func (n *fakeNode) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if number == nil {
		// The latest header is the one at the node's head.
		n.headerCalls["latest"]++
		if err := n.headerErrors["latest"]; err != nil {
			return nil, err
		}
		if n.blockNumberErr != nil {
			return nil, n.blockNumberErr
		}
		return n.headers[strconv.FormatUint(n.blockNumber, 10)], nil
	}
	key := number.String()
	n.headerCalls[key]++
	if err := n.headerErrors[key]; err != nil {
		return nil, err
	}
	return n.headers[key], nil
}

func (n *fakeNode) BlockByNumber(ctx context.Context, number *big.Int) (*types.Block, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.blockCalls++
	if number == nil || !number.IsUint64() {
		return nil, errors.New("invalid block-body request")
	}
	position := number.Uint64()
	if err := n.blockErrors[position]; err != nil {
		return nil, err
	}
	block := n.blocks[position]
	if block == nil {
		return nil, errors.New("block-body path must not be used during runtime provisioning")
	}
	return block, nil
}

func (n *fakeNode) TransactionReceipt(ctx context.Context, hash common.Hash) (*types.Receipt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.receiptCalls++
	// Only a block exposed with a transaction (exposeTransferBlock) has a
	// receipt to answer; provisioning must never come here.
	if receipt := n.receipts[hash]; receipt != nil {
		return receipt, nil
	}
	return nil, errors.New("receipt path must not be used during runtime provisioning")
}

// TransactionByHash is the by-hash capability historical import requires. The
// runtime refuses to compose a network whose node lacks it, so this fake must
// have it — and must still refuse to answer, because nothing in provisioning
// reads a transaction.
func (n *fakeNode) TransactionByHash(ctx context.Context, _ common.Hash) (*types.Transaction, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return nil, false, errors.New("by-hash path must not be used during runtime provisioning")
}

type nodeCallSnapshot struct {
	chainID, blockNumber, numericHeader, safeHeader, finalizedHeader, blocks, receipts int
}

func (n *fakeNode) calls() nodeCallSnapshot {
	n.mu.Lock()
	defer n.mu.Unlock()
	numericHeaders := 0
	for key, calls := range n.headerCalls {
		if key != big.NewInt(int64(gethrpc.SafeBlockNumber)).String() &&
			key != big.NewInt(int64(gethrpc.FinalizedBlockNumber)).String() {
			numericHeaders += calls
		}
	}
	return nodeCallSnapshot{
		chainID: n.chainIDCalls, blockNumber: n.headerCalls["latest"],
		numericHeader:   numericHeaders,
		safeHeader:      n.headerCalls[big.NewInt(int64(gethrpc.SafeBlockNumber)).String()],
		finalizedHeader: n.headerCalls[big.NewInt(int64(gethrpc.FinalizedBlockNumber)).String()],
		blocks:          n.blockCalls, receipts: n.receiptCalls,
	}
}

func (n *fakeNode) setChainID(chainID int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.chainID = big.NewInt(chainID)
}

func (n *fakeNode) exposeEmptyBlock(position uint64) *types.Block {
	n.mu.Lock()
	defer n.mu.Unlock()
	header := n.headers[strconv.FormatUint(position, 10)]
	if header == nil {
		return nil
	}
	block := types.NewBlockWithHeader(header)
	n.blocks[position] = block
	return block
}

type fakeHistoryClient struct{}

func (*fakeHistoryClient) ListNormalTransactions(context.Context, int64, string, int64, int64, int, int) ([]etherscan.Transaction, error) {
	return nil, nil
}

func (*fakeHistoryClient) ListInternalTransactions(context.Context, int64, string, int64, int64, int, int) ([]etherscan.Transaction, error) {
	return nil, nil
}

func (*fakeHistoryClient) ListERC20TransferLogs(context.Context, int64, string, string, bool, int64, int64, int, int) ([]etherscan.TransferLog, error) {
	return nil, nil
}

func (*fakeHistoryClient) GetTransactionByHash(context.Context, int64, string) (etherscan.ProxyTransaction, error) {
	return etherscan.ProxyTransaction{}, nil
}

func (*fakeHistoryClient) GetTransactionReceipt(context.Context, int64, string) (etherscan.TransactionReceipt, error) {
	return etherscan.TransactionReceipt{}, nil
}

func (*fakeHistoryClient) GetBlockByNumber(context.Context, int64, int64) (etherscan.BlockIdentity, error) {
	return etherscan.BlockIdentity{}, nil
}

type fakeTerminalVerifier struct {
	name string
}

type failingTerminalVerifier struct {
	name  string
	calls int
}

func (v *failingTerminalVerifier) Name() string { return v.name }

func (v *failingTerminalVerifier) VerifyTerminal(
	context.Context,
	historyevm.TerminalVerificationRequest,
) (historyevm.TerminalEvidence, error) {
	v.calls++
	return historyevm.TerminalEvidence{}, errors.New("provider response contained secret material")
}

func (v *fakeTerminalVerifier) Name() string {
	if v == nil {
		return ""
	}
	return v.name
}

func (v *fakeTerminalVerifier) VerifyTerminal(
	_ context.Context,
	request historyevm.TerminalVerificationRequest,
) (historyevm.TerminalEvidence, error) {
	return historyevm.TerminalEvidence{
		Verifier: v.name, Provider: request.Provider, ChainID: request.ChainID,
		IndexedThrough: request.FrozenPosition, BoundaryHash: request.FrozenBlockHash,
	}, nil
}

type runtimeNetworkFixture struct {
	network evmruntime.Network
	node    *fakeNode
	assetID uuid.UUID
}

func seedRuntimeNetwork(
	t *testing.T,
	db *gorm.DB,
	blockchainID uuid.UUID,
	evmChainID int64,
	mode models.ConfirmationPolicyMode,
) runtimeNetworkFixture {
	t.Helper()
	coinID, logicalChainID, assetID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "evm-runtime-" + uuid.NewString(), Name: "Runtime Native",
		Symbol: "RUN", IsActive: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed runtime coin: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: logicalChainID, Code: "evm-runtime-chain-" + uuid.NewString(), Name: "Runtime EVM",
		Symbol: "RUN", NativeCoinID: &coinID, IsActive: true, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed runtime chain: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: blockchainID, ChainID: logicalChainID, Name: "Runtime EVM Network", Symbol: "RUN",
		Network:   models.BlockchainNetwork("RUNTIME_" + strings.ToUpper(uuid.NewString())),
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed runtime blockchain: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ChainRuntimeIdentity{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: strconv.FormatInt(evmChainID, 10),
		ActivatedAt: now, CreatedBy: "runtime-test", ChangeReason: "runtime identity fixture", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed runtime identity: %v", err)
	}
	manifest := fmt.Sprintf(
		`[{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}}]`,
		assetID,
	)
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 1, Manifest: datatypes.JSON([]byte(manifest)),
		AssetCount: 1, ContentHash: "runtime-" + uuid.NewString(), CreatedBy: "runtime-test",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed runtime allowlist: %v", err)
	}
	decimals := 18
	if err := db.Omit(clause.Associations).Create(&models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: blockchainID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed runtime native asset: %v", err)
	}

	policyID := uuid.New()
	policy := models.ConfirmationPolicy{
		ID: policyID, BlockchainID: blockchainID, Version: 1, Mode: mode,
		CreatedBy: "runtime-test", ChangeReason: "runtime composition fixture",
		ActivatedAt: now, CreatedAt: now,
	}
	switch mode {
	case models.ConfirmationPolicyModeCount:
		required := int64(12)
		policy.RequiredConfirmationCount = &required
	case models.ConfirmationPolicyModeSafeTag:
		target := models.ConfirmationPhaseSafe
		policy.TargetPhase = &target
	case models.ConfirmationPolicyModeFinalizedTag:
		target := models.ConfirmationPhaseFinalized
		policy.TargetPhase = &target
	default:
		t.Fatalf("unsupported EVM test policy %q", mode)
	}
	if err := db.Omit(clause.Associations).Create(&policy).Error; err != nil {
		t.Fatalf("seed runtime confirmation policy: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicyHead{
		BlockchainID: blockchainID, PolicyID: policyID, PolicyVersion: 1,
		ActivatedBy: "runtime-test", ActivationReason: "runtime composition fixture",
		ActivatedAt: now, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed runtime confirmation policy head: %v", err)
	}

	node := newFakeNode(evmChainID, 41)
	return runtimeNetworkFixture{
		node: node, assetID: assetID,
		network: evmruntime.Network{
			BlockchainID: blockchainID, ChainID: evmChainID, NodeProvider: "test-node",
			Node: node, History: &fakeHistoryClient{},
			TerminalVerifier: &fakeTerminalVerifier{name: "test_indexed_through"},
		},
	}
}

func testRuntimeConfig() evmruntime.Config {
	history := historybackfill.DefaultConfig()
	history.WorkerID = "runtime-test-" + uuid.NewString()
	history.LeaseDuration = 10 * time.Second
	history.HeartbeatPeriod = 2 * time.Second
	history.PollPeriod = 50 * time.Millisecond
	history.RetryBaseDelay = 10 * time.Millisecond
	history.RetryMaximumDelay = 100 * time.Millisecond
	history.AttemptTimeout = 5 * time.Second
	history.ShutdownBudget = time.Second
	return evmruntime.Config{
		Owner: "runtime-test", MaxReorgDepth: testMaxReorgDepth,
		// Strictly greater than AttemptTimeout + ShutdownBudget: the task
		// deadline must outlast a whole attempt AND the budget that records its
		// outcome, or the task timeout kills the attempt before it can.
		History: history, HistoryTaskTimeout: 7 * time.Second,
	}
}

func TestBundleCompositionIsDeterministicCanonicalAndDefensive(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	lowID := uuid.MustParse("10000000-0000-0000-0000-000000000001")
	highID := uuid.MustParse("20000000-0000-0000-0000-000000000002")
	low := seedRuntimeNetwork(t, db, lowID, 1, models.ConfirmationPolicyModeCount)
	high := seedRuntimeNetwork(t, db, highID, 56, models.ConfirmationPolicyModeCount)
	networks := []evmruntime.Network{high.network, low.network}

	bundle, err := evmruntime.NewBundle(context.Background(), db, networks, testRuntimeConfig())
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}
	if bundle.Ready() || bundle.ActivationHook() != nil || bundle.Tasks() != nil {
		t.Fatal("unprovisioned runtime exposed readiness, activation, or money-processing tasks")
	}
	if _, err := bundle.EnqueueExistingWallets(context.Background(), 1); err == nil ||
		!errors.Is(err, evmruntime.ErrInvalidConfiguration) {
		t.Fatalf("unprovisioned existing-wallet enrollment error = %v", err)
	}

	wantIDs := []uuid.UUID{lowID, highID}
	if got := bundle.NetworkIDs(); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("network IDs = %v, want %v", got, wantIDs)
	}
	first := bundle.NetworkIDs()
	first[0] = uuid.Nil
	networks[0].BlockchainID = uuid.Nil
	if got := bundle.NetworkIDs(); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("network IDs changed through caller-owned slices: got %v, want %v", got, wantIDs)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision canonical EVM runtime: %v", err)
	}
	if !bundle.Ready() || bundle.ActivationHook() == nil {
		t.Fatal("provisioned canonical runtime did not expose readiness and atomic activation")
	}
	hook := bundle.ActivationHook()
	knownErr := hook.WalletActivated(
		context.Background(), db, walletallocation.Job{BlockchainID: lowID},
		walletallocation.Allocation{}, time.Now().UTC(),
	)
	if knownErr == nil || !strings.Contains(knownErr.Error(), "invalid activated wallet identity") {
		t.Fatalf("configured activation plan probe error = %v", knownErr)
	}
	unknownErr := hook.WalletActivated(
		context.Background(), db, walletallocation.Job{BlockchainID: uuid.New()},
		walletallocation.Allocation{}, time.Now().UTC(),
	)
	var safe *walletallocation.SafeError
	if !errors.As(unknownErr, &safe) || safe.Code != "history_plan_unavailable" {
		t.Fatalf("unconfigured activation plan probe error = %v", unknownErr)
	}
	enrollment, err := bundle.EnqueueExistingWallets(context.Background(), 1)
	if err != nil || enrollment.Processed != 0 || enrollment.Remaining != 0 {
		t.Fatalf("empty existing-wallet cutover pass = %+v, err %v", enrollment, err)
	}

	wantTaskNames := []string{
		"canonical-evm-live-" + lowID.String(),
		"canonical-evm-confirmation-" + lowID.String(),
		"canonical-evm-watchdog-" + lowID.String(),
		"canonical-evm-live-" + highID.String(),
		"canonical-evm-confirmation-" + highID.String(),
		"canonical-evm-watchdog-" + highID.String(),
		"canonical-evm-history-backfill",
	}
	tasks := bundle.Tasks()
	if len(tasks) != len(wantTaskNames) {
		t.Fatalf("task count = %d, want %d", len(tasks), len(wantTaskNames))
	}
	gotTaskNames := make([]string, 0, len(tasks))
	seen := make(map[string]struct{}, len(tasks))
	for _, task := range tasks {
		gotTaskNames = append(gotTaskNames, task.Name)
		lowerName := strings.ToLower(task.Name)
		if strings.Contains(lowerName, "evmblocks") || strings.Contains(lowerName, "walletsync") ||
			strings.Contains(lowerName, "legacy") {
			t.Fatalf("runtime emitted legacy task %q", task.Name)
		}
		if _, duplicate := seen[task.Name]; duplicate {
			t.Fatalf("runtime emitted duplicate task %q", task.Name)
		}
		seen[task.Name] = struct{}{}
		if task.Timeout <= 0 || task.CycleDelay == nil || *task.CycleDelay <= 0 || task.Do == nil {
			t.Fatalf("task %q is not a bounded recurring task: %#v", task.Name, task)
		}
	}
	if !reflect.DeepEqual(gotTaskNames, wantTaskNames) {
		t.Fatalf("task names = %v, want %v", gotTaskNames, wantTaskNames)
	}
}

func TestNewBundleValidationIsAllOrNothing(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	validID := uuid.MustParse("10000000-0000-0000-0000-000000000011")
	missingID := uuid.MustParse("f0000000-0000-0000-0000-000000000012")
	valid := seedRuntimeNetwork(t, db, validID, 1, models.ConfirmationPolicyModeCount)
	missingNode := newFakeNode(8453, 41)
	missing := evmruntime.Network{
		BlockchainID: missingID, ChainID: 8453, NodeProvider: "test-node",
		Node: missingNode, History: &fakeHistoryClient{},
		TerminalVerifier: &fakeTerminalVerifier{name: "test_indexed_through"},
	}

	bundle, err := evmruntime.NewBundle(
		context.Background(), db, []evmruntime.Network{missing, valid.network}, testRuntimeConfig(),
	)
	if err == nil || bundle != nil || !strings.Contains(err.Error(), "runtime identity") {
		t.Fatalf("partial runtime result = bundle:%v err:%v", bundle, err)
	}
	if calls := valid.node.calls(); calls.chainID == 0 || calls.numericHeader == 0 {
		t.Fatalf("valid first network was not preflighted before later failure: %+v", calls)
	}
	assertRuntimeHasNoStartupWrites(t, db)
}

func TestNewBundleRejectsUnboundedExistingWalletEnrollment(t *testing.T) {
	for _, limit := range []int{-1, 10_001} {
		config := testRuntimeConfig()
		config.ExistingWalletEnrollmentLimit = limit
		bundle, err := evmruntime.NewBundle(
			context.Background(), new(gorm.DB), []evmruntime.Network{{}}, config,
		)
		if err == nil || bundle != nil || !strings.Contains(err.Error(), "enrollment limit") {
			t.Fatalf("enrollment limit %d result = bundle:%v err:%v", limit, bundle, err)
		}
	}
}

func TestNewBundleRejectsMissingDependenciesWithoutStartupWrites(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*evmruntime.Network)
	}{
		{name: "history client", mutate: func(network *evmruntime.Network) { network.History = nil }},
		{name: "terminal verifier", mutate: func(network *evmruntime.Network) { network.TerminalVerifier = nil }},
		{name: "noncanonical provider", mutate: func(network *evmruntime.Network) { network.NodeProvider = " test-node " }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			fixture := seedRuntimeNetwork(t, db, uuid.New(), 1, models.ConfirmationPolicyModeCount)
			test.mutate(&fixture.network)
			bundle, err := evmruntime.NewBundle(
				context.Background(), db, []evmruntime.Network{fixture.network}, testRuntimeConfig(),
			)
			if err == nil || bundle != nil || !errors.Is(err, evmruntime.ErrInvalidConfiguration) {
				t.Fatalf("invalid dependency result = bundle:%v err:%v", bundle, err)
			}
			assertRuntimeHasNoStartupWrites(t, db)
		})
	}
}

func TestNewBundleRejectsDuplicateNetworkAndNumericChainIdentities(t *testing.T) {
	t.Run("duplicate blockchain UUID", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := seedRuntimeNetwork(t, db, uuid.New(), 1, models.ConfirmationPolicyModeCount)
		bundle, err := evmruntime.NewBundle(
			context.Background(), db,
			[]evmruntime.Network{fixture.network, fixture.network}, testRuntimeConfig(),
		)
		if err == nil || bundle != nil || !strings.Contains(err.Error(), "duplicate blockchain") {
			t.Fatalf("duplicate blockchain result = bundle:%v err:%v", bundle, err)
		}
		assertRuntimeHasNoStartupWrites(t, db)
	})

	t.Run("duplicate numeric chain ID", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		first := seedRuntimeNetwork(t, db, uuid.New(), 56, models.ConfirmationPolicyModeCount)
		second := first.network
		second.BlockchainID = uuid.New()
		second.Node = newFakeNode(56, 41)
		bundle, err := evmruntime.NewBundle(
			context.Background(), db,
			[]evmruntime.Network{first.network, second}, testRuntimeConfig(),
		)
		if err == nil || bundle != nil || !strings.Contains(err.Error(), "chain ID 56 is shared") {
			t.Fatalf("duplicate chain ID result = bundle:%v err:%v", bundle, err)
		}
		assertRuntimeHasNoStartupWrites(t, db)
	})
}

func TestNewBundleRejectsRPCIdentityMismatch(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedRuntimeNetwork(t, db, uuid.New(), 1, models.ConfirmationPolicyModeCount)
	fixture.network.Node = newFakeNode(56, 41)
	bundle, err := evmruntime.NewBundle(
		context.Background(), db, []evmruntime.Network{fixture.network}, testRuntimeConfig(),
	)
	if err == nil || bundle != nil || !strings.Contains(err.Error(), "differs from configured 1") {
		t.Fatalf("RPC identity mismatch result = bundle:%v err:%v", bundle, err)
	}
	assertRuntimeHasNoStartupWrites(t, db)
}

func TestNewBundleRejectsConfiguredIdentityThatDiffersFromImmutableDatabaseBinding(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedRuntimeNetwork(t, db, uuid.New(), 1, models.ConfirmationPolicyModeCount)
	mismatchedNode := newFakeNode(56, 41)
	fixture.network.ChainID = 56
	fixture.network.Node = mismatchedNode

	bundle, err := evmruntime.NewBundle(
		context.Background(), db, []evmruntime.Network{fixture.network}, testRuntimeConfig(),
	)
	if err == nil || bundle != nil || !strings.Contains(err.Error(), "runtime identity eip155:1 differs from configured eip155:56") {
		t.Fatalf("database identity mismatch result = bundle:%v err:%v", bundle, err)
	}
	if calls := mismatchedNode.calls(); calls != (nodeCallSnapshot{}) {
		t.Fatalf("database identity mismatch reached the RPC endpoint: %+v", calls)
	}
	assertRuntimeHasNoStartupWrites(t, db)
}

func TestProvisionRechecksEveryRPCIdentityBeforeAnyStartupWrite(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	lowID := uuid.MustParse("10000000-0000-0000-0000-000000000021")
	highID := uuid.MustParse("f0000000-0000-0000-0000-000000000022")
	low := seedRuntimeNetwork(t, db, lowID, 1, models.ConfirmationPolicyModeCount)
	high := seedRuntimeNetwork(t, db, highID, 56, models.ConfirmationPolicyModeCount)
	bundle, err := evmruntime.NewBundle(
		context.Background(), db,
		[]evmruntime.Network{high.network, low.network}, testRuntimeConfig(),
	)
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}
	lowBefore, highBefore := low.node.calls(), high.node.calls()
	high.node.setChainID(8453)

	err = bundle.Provision(context.Background())
	if err == nil || !strings.Contains(err.Error(), "node identity") ||
		!strings.Contains(err.Error(), "differs from configured 56") {
		t.Fatalf("switched RPC provision error = %v", err)
	}
	lowAfter, highAfter := low.node.calls(), high.node.calls()
	if lowAfter.chainID != lowBefore.chainID+1 || highAfter.chainID != highBefore.chainID+1 {
		t.Fatalf(
			"provision did not recheck the complete identity set: low=%+v/%+v high=%+v/%+v",
			lowBefore, lowAfter, highBefore, highAfter,
		)
	}
	assertRuntimeHasNoStartupWrites(t, db)
}

func TestProvisionPersistsNoNetworkWhenASecondRuntimeBecomesInvalid(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	firstID := uuid.MustParse("10000000-0000-0000-0000-000000000031")
	secondID := uuid.MustParse("f0000000-0000-0000-0000-000000000032")
	first := seedRuntimeNetwork(t, db, firstID, 1, models.ConfirmationPolicyModeCount)
	second := seedRuntimeNetwork(t, db, secondID, 56, models.ConfirmationPolicyModeCount)
	bundle, err := evmruntime.NewBundle(
		context.Background(), db,
		[]evmruntime.Network{second.network, first.network}, testRuntimeConfig(),
	)
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}

	haltedCheckpointID := uuid.New()
	anchorPosition := int64(second.node.blockNumber - testMaxReorgDepth)
	anchorHeader := second.node.headers[strconv.FormatInt(anchorPosition, 10)]
	anchorID := uuid.New()
	anchorHash := strings.ToLower(anchorHeader.Hash().Hex())
	parentHash := strings.ToLower(anchorHeader.ParentHash.Hex())
	blockTime := time.Unix(int64(anchorHeader.Time), 0).UTC()
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID: anchorID, BlockchainID: secondID, Position: anchorPosition,
		BlockHash: &anchorHash, ParentHash: &parentHash, BlockTime: &blockTime,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityProvisional,
		Metadata: datatypes.JSON([]byte(`{"bootstrap":true}`)), CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed halted second runtime anchor: %v", err)
	}
	observedPosition := int64(second.node.blockNumber)
	observedHash := strings.ToLower(second.node.headers[strconv.FormatUint(second.node.blockNumber, 10)].Hash().Hex())
	lag := observedPosition - anchorPosition
	haltReason := "operator_halt"
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: haltedCheckpointID, BlockchainID: secondID, Stream: chainevm.Stream,
		NextPosition: anchorPosition + 1, LastBlockID: &anchorID, LastBlockHash: &anchorHash,
		AllowlistRevision: 1, Version: 1, ObservedPosition: &observedPosition,
		ObservedHash: &observedHash, NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: true, ScannerLag: &lag, HaltedAt: &now, HaltReason: &haltReason,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed halted second runtime checkpoint: %v", err)
	}
	err = bundle.Provision(context.Background())
	if err == nil || !errors.Is(err, scan.ErrHalted) {
		t.Fatalf("atomic runtime provision error = %v", err)
	}
	if bundle.Ready() || bundle.Tasks() != nil || bundle.ActivationHook() != nil {
		t.Fatal("failed atomic provision exposed runtime readiness, tasks, or activation")
	}
	var firstCheckpoints, firstBlocks int64
	if err := db.Model(&models.ChainSyncCheckpoint{}).Where("blockchain_id = ?", firstID).
		Count(&firstCheckpoints).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.ChainBlock{}).Where("blockchain_id = ?", firstID).
		Count(&firstBlocks).Error; err != nil {
		t.Fatal(err)
	}
	if firstCheckpoints != 0 || firstBlocks != 0 {
		t.Fatalf("first runtime leaked checkpoint/block rows after second failure: %d/%d", firstCheckpoints, firstBlocks)
	}
	var secondCheckpoint models.ChainSyncCheckpoint
	if err := db.First(&secondCheckpoint, "id = ?", haltedCheckpointID).Error; err != nil || secondCheckpoint.HaltedAt == nil {
		t.Fatalf("pre-existing halted checkpoint changed after rollback: %+v, err %v", secondCheckpoint, err)
	}
}

func TestProvisionRejectsHistoricalCoverageBeforeAnyCheckpointWrite(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedRuntimeNetwork(t, db, uuid.New(), 1, models.ConfirmationPolicyModeCount)
	verifier := &failingTerminalVerifier{name: "test_indexed_through"}
	fixture.network.TerminalVerifier = verifier
	bundle, err := evmruntime.NewBundle(
		context.Background(), db, []evmruntime.Network{fixture.network}, testRuntimeConfig(),
	)
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}
	err = bundle.Provision(context.Background())
	if err == nil || strings.Contains(err.Error(), "secret") ||
		!strings.Contains(err.Error(), "terminal coverage is unavailable") {
		t.Fatalf("history coverage admission error = %v", err)
	}
	if verifier.calls != 1 {
		t.Fatalf("history coverage verifier calls = %d, want fail-fast 1", verifier.calls)
	}
	if bundle.Ready() || bundle.Tasks() != nil || bundle.ActivationHook() != nil {
		t.Fatal("history coverage failure exposed runtime readiness, tasks, or activation")
	}
	assertRuntimeHasNoStartupWrites(t, db)
}

// TestAnUnprovableVerifierProvisionsDepositsAndStillRefusesCompletion is the
// other side of the test above, and the difference between the two is the whole
// distinction this gate has to make.
//
// A verifier that cannot ANSWER for the boundary about to be frozen must stop
// provisioning: unreachable, wrong key, indexed below H — provisioning through
// one of those hands out activations that retry forever. That is the test above,
// and it still holds.
//
// A verifier that answers, permanently, "what I can prove is not what completion
// asserts" is a different fact, and it is the one mainnet deliberately selects:
// selectCanonicalTerminalVerifier returns NewUnprovableTerminalVerifier for
// provider_boundary_block because serving the frozen boundary block is not
// evidence that the account index is complete through it. Failing provisioning
// on that verdict took the deposit lane down with the history lane, and every
// mainnet EVM deployment refused to boot — while the code that chose it recorded
// the opposite intent, that the runtime runs deposit-only and the activation
// "never becomes complete".
//
// Both halves are asserted on one runtime because either alone is a defect:
// deposits without the refusal is the money bug (a wallet marked 'completed' on
// coverage nothing proved becomes sweepable carrying deposits nobody
// enumerated), and the refusal without deposits is the outage.
func TestAnUnprovableVerifierProvisionsDepositsAndStillRefusesCompletion(t *testing.T) {
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1, models.ConfirmationPolicyModeCount)
	unprovable, err := historyevm.NewUnprovableTerminalVerifier(
		"provider_boundary_block",
		"it proves the provider can serve the frozen boundary block, not that the "+
			"account or logs index is complete through it")
	if err != nil {
		t.Fatalf("build the unprovable verifier: %v", err)
	}
	fixture.network.TerminalVerifier = unprovable
	bundle, err := evmruntime.NewBundle(
		ctx, db, []evmruntime.Network{fixture.network}, testRuntimeConfig(),
	)
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}

	// HALF ONE — the deposit lane provisions. Ready and ActivationHook are what
	// app.New aborts the whole process on, and the checkpoint is the H/H+1
	// handoff without which the live scanner observes no deposit at all.
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("an unprovable terminal verifier blocked deposit provisioning: %v", err)
	}
	if !bundle.Ready() || bundle.ActivationHook() == nil || len(bundle.Tasks()) == 0 {
		t.Fatalf("provisioned runtime exposed ready:%v activation:%v tasks:%d",
			bundle.Ready(), bundle.ActivationHook() != nil, len(bundle.Tasks()))
	}
	var checkpoints int64
	if err := db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ?", blockchainID).Count(&checkpoints).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoints != 1 {
		t.Fatalf("provisioned checkpoints = %d, want exactly the H/H+1 anchor", checkpoints)
	}

	// HALF TWO — a history activation on that same runtime still refuses to
	// certify, and refuses DURABLY. Retrying would leave the wallet at 'running'
	// forever, which reads as healthy; 'completed' would be the money defect.
	verified := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
		ChainAssetID: fixture.assetID, BlockchainID: blockchainID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		AllowlistRevision: 1, VerifiedPosition: &verified,
		Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("admit the native asset for deposits: %v", err)
	}
	walletID := seedRuntimeDepositWallet(t, db, blockchainID, fixture.assetID,
		"unprovable", 1, time.Now().UTC().Add(-time.Hour), 1)
	enrolled, err := bundle.EnqueueExistingWallets(ctx, 5)
	if err != nil || enrolled.Processed != 1 {
		t.Fatalf("enrollment = %#v, %v; a runtime that provisions must still enroll", enrolled, err)
	}

	var historyTask *tasks.Task
	emitted := bundle.Tasks()
	for index := range emitted {
		if emitted[index].Name == "canonical-evm-history-backfill" {
			historyTask = &emitted[index]
		}
	}
	if historyTask == nil {
		t.Fatal("provisioned runtime emitted no history task")
	}
	// One pass per stream. The task surfaces the permanent refusal rather than
	// swallowing it — a lane that reports nothing is indistinguishable from a
	// lane with nothing to do — and it must name the code, not a generic
	// provider error, or an operator retries instead of configuring a verifier
	// that can answer. The retry budget is 5, so a merely RETRYABLE refusal
	// would leave the wallet 'pending' below and fail this test.
	for attempt := 0; attempt < 2; attempt++ {
		err := historyTask.Do(ctx)
		if err != nil && !strings.Contains(err.Error(), "history_evm_terminal_coverage_unprovable") {
			t.Fatalf("history task %d returned %v, want the unprovable refusal", attempt, err)
		}
	}

	var status string
	if err := db.Raw(
		`SELECT history_sync_status FROM deposit_wallets WHERE id = ?`, walletID,
	).Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	if status != "failed" {
		t.Fatalf("wallet history status = %q, want a durable 'failed'; 'completed' "+
			"would publish an address as fully read on coverage the verifier "+
			"explicitly refused to certify, and nothing ever re-runs it", status)
	}
	var job models.HistoryBackfillJob
	if err := db.First(&job, "deposit_wallet_id = ?", walletID).Error; err != nil {
		t.Fatalf("load the refused job: %v", err)
	}
	if job.Status != models.HistoryBackfillJobStatusFailed || job.LastError == nil ||
		!strings.Contains(*job.LastError, "history_evm_terminal_coverage_unprovable") {
		t.Fatalf("refused job = status:%s error:%v; an operator who cannot tell this "+
			"apart from a provider outage will retry instead of configuring a "+
			"verifier that can answer", job.Status, job.LastError)
	}
}

func TestNewBundleFailsClosedWhenRequiredFinalityTagIsUnavailable(t *testing.T) {
	tests := []struct {
		name string
		mode models.ConfirmationPolicyMode
		tag  string
	}{
		{name: "safe", mode: models.ConfirmationPolicyModeSafeTag, tag: "safe"},
		{name: "finalized", mode: models.ConfirmationPolicyModeFinalizedTag, tag: "finalized"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			fixture := seedRuntimeNetwork(t, db, uuid.New(), 1, test.mode)
			// The fake deliberately returns an empty response for standard tags.
			// Count-policy runtimes tolerate that, while required-tag policies must not.
			bundle, err := evmruntime.NewBundle(
				context.Background(), db, []evmruntime.Network{fixture.network}, testRuntimeConfig(),
			)
			if err == nil || bundle != nil || !strings.Contains(err.Error(), "finality-tag preflight") ||
				!strings.Contains(err.Error(), test.tag+" EVM head") {
				t.Fatalf("required %s tag result = bundle:%v err:%v", test.tag, bundle, err)
			}
			assertRuntimeHasNoStartupWrites(t, db)
		})
	}
}

func TestProvisionPersistsReceiptFreeHHandoff(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1, models.ConfirmationPolicyModeCount)
	bundle, err := evmruntime.NewBundle(
		context.Background(), db, []evmruntime.Network{fixture.network}, testRuntimeConfig(),
	)
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}
	before := fixture.node.calls()
	if before.blocks != 0 || before.receipts != 0 {
		t.Fatalf("composition read block bodies or receipts: %+v", before)
	}

	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision canonical EVM runtime: %v", err)
	}
	after := fixture.node.calls()
	if after.blocks != 0 || after.receipts != 0 {
		t.Fatalf("provision read block bodies or receipts: %+v", after)
	}
	if after.numericHeader <= before.numericHeader || after.blockNumber <= before.blockNumber {
		t.Fatalf("provision did not refresh and bind the authoritative header: before=%+v after=%+v", before, after)
	}

	var checkpoint models.ChainSyncCheckpoint
	if err := db.First(
		&checkpoint, "blockchain_id = ? AND stream = ?", blockchainID, chainevm.Stream,
	).Error; err != nil {
		t.Fatalf("load provisioned checkpoint: %v", err)
	}
	wantPosition := int64(fixture.node.blockNumber - testMaxReorgDepth)
	wantHash := strings.ToLower(fixture.node.headers[strconv.FormatInt(wantPosition, 10)].Hash().Hex())
	if checkpoint.NextPosition != wantPosition+1 || checkpoint.LastBlockID == nil ||
		checkpoint.LastBlockHash == nil || *checkpoint.LastBlockHash != wantHash ||
		checkpoint.ObservedPosition == nil || *checkpoint.ObservedPosition != int64(fixture.node.blockNumber) ||
		checkpoint.ScannerLag == nil || *checkpoint.ScannerLag != int64(testMaxReorgDepth) ||
		checkpoint.AllowlistRevision != 1 || checkpoint.Version != 1 || checkpoint.ScannerStale ||
		checkpoint.LastSuccessfulScanAt == nil {
		t.Fatalf("provisioned H/H+1 checkpoint = %#v", checkpoint)
	}

	var anchor models.ChainBlock
	if err := db.First(&anchor, "id = ? AND blockchain_id = ?", *checkpoint.LastBlockID, blockchainID).Error; err != nil {
		t.Fatalf("load provisioned anchor: %v", err)
	}
	if anchor.Position != wantPosition || anchor.BlockHash == nil || *anchor.BlockHash != wantHash ||
		anchor.Status != models.ChainBlockStatusCanonical {
		t.Fatalf("provisioned canonical anchor = %#v", anchor)
	}

	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("idempotent reprovision: %v", err)
	}
	var checkpoints, anchors int64
	if err := db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", blockchainID, chainevm.Stream).Count(&checkpoints).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.ChainBlock{}).
		Where("blockchain_id = ? AND position = ?", blockchainID, wantPosition).Count(&anchors).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoints != 1 || anchors != 1 {
		t.Fatalf("reprovision duplicated H/H+1 state: checkpoints=%d anchors=%d", checkpoints, anchors)
	}
	finalCalls := fixture.node.calls()
	if finalCalls.blocks != 0 || finalCalls.receipts != 0 {
		t.Fatalf("reprovision read block bodies or receipts: %+v", finalCalls)
	}
}

func TestLiveTaskRejectsConfirmationPolicyHeadDriftWithoutAdvancingCheckpoint(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1, models.ConfirmationPolicyModeCount)
	bundle, err := evmruntime.NewBundle(
		context.Background(), db, []evmruntime.Network{fixture.network}, testRuntimeConfig(),
	)
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision canonical EVM runtime: %v", err)
	}
	before := loadRuntimeCheckpoint(t, db, blockchainID)
	if before.LastBlockHash == nil {
		t.Fatal("provisioned checkpoint has no H hash")
	}

	activateReplacementCountPolicy(t, db, blockchainID)
	nextBlock := fixture.node.exposeEmptyBlock(uint64(before.NextPosition))
	if nextBlock == nil {
		t.Fatalf("fake node has no prepared block at checkpoint position %d", before.NextPosition)
	}
	liveTaskName := "canonical-evm-live-" + blockchainID.String()
	var liveTask func(context.Context) error
	for _, task := range bundle.Tasks() {
		if task.Name == liveTaskName {
			liveTask = task.Do
			break
		}
	}
	if liveTask == nil {
		t.Fatalf("canonical runtime has no task %q", liveTaskName)
	}
	err = liveTask(context.Background())
	if err == nil || !strings.Contains(err.Error(), "confirmation policy head drifted") {
		t.Fatalf("policy-drift live task error = %v", err)
	}

	after := loadRuntimeCheckpoint(t, db, blockchainID)
	if after.NextPosition != before.NextPosition || after.LastBlockID == nil || before.LastBlockID == nil ||
		*after.LastBlockID != *before.LastBlockID || after.LastBlockHash == nil ||
		*after.LastBlockHash != *before.LastBlockHash || after.Version != before.Version ||
		!after.ScannerStale || after.LastError == nil || *after.LastError != "commit_failed" {
		t.Fatalf("policy drift changed or failed to quarantine checkpoint: before=%#v after=%#v", before, after)
	}
	var nextBlockCount int64
	if err := db.Model(&models.ChainBlock{}).Where(
		"blockchain_id = ? AND position = ?", blockchainID, int64(nextBlock.NumberU64()),
	).Count(&nextBlockCount).Error; err != nil {
		t.Fatal(err)
	}
	if nextBlockCount != 0 {
		t.Fatalf("policy drift committed %d canonical H+1 blocks", nextBlockCount)
	}
}

func loadRuntimeCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) models.ChainSyncCheckpoint {
	t.Helper()
	var checkpoint models.ChainSyncCheckpoint
	if err := db.First(
		&checkpoint, "blockchain_id = ? AND stream = ?", blockchainID, chainevm.Stream,
	).Error; err != nil {
		t.Fatalf("load runtime checkpoint: %v", err)
	}
	return checkpoint
}

func activateReplacementCountPolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) {
	t.Helper()
	now := time.Now().UTC().Add(-100 * time.Millisecond).Truncate(time.Microsecond)
	required := int64(24)
	policyID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicy{
		ID: policyID, BlockchainID: blockchainID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "runtime-test", ChangeReason: "exercise immutable runtime policy pin",
		ActivatedAt: now, CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed replacement confirmation policy: %v", err)
	}
	result := db.Exec(`
		UPDATE confirmation_policy_heads
		SET policy_id = ?, policy_version = 1,
			activated_at = ?, updated_at = ?
		WHERE blockchain_id = ?
	`, policyID, now, now, blockchainID)
	if result.Error != nil {
		t.Fatalf("activate replacement confirmation policy: %v", result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("replacement confirmation policy updated %d heads", result.RowsAffected)
	}
}

func assertRuntimeHasNoStartupWrites(t *testing.T, db *gorm.DB) {
	t.Helper()
	tables := []string{"chain_sync_checkpoints", "chain_blocks", "history_backfill_jobs"}
	sort.Strings(tables)
	for _, table := range tables {
		var count int64
		if err := db.Table(table).Count(&count).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("failed runtime construction wrote %d rows to %s", count, table)
		}
	}
}

// blockOnlyNode is a node that can walk blocks and name its chain but cannot
// read a transaction by hash — the shape of every EVM node without
// eth_getTransactionByHash exposed.
//
// It forwards to *fakeNode explicitly instead of embedding it: embedding would
// promote TransactionByHash, and the refusal under test would be unobservable.
type blockOnlyNode struct{ inner *fakeNode }

func (n blockOnlyNode) ChainID(ctx context.Context) (*big.Int, error) {
	return n.inner.ChainID(ctx)
}

func (n blockOnlyNode) BlockNumber(ctx context.Context) (uint64, error) {
	return n.inner.BlockNumber(ctx)
}

func (n blockOnlyNode) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	return n.inner.HeaderByNumber(ctx, number)
}

func (n blockOnlyNode) BlockByNumber(ctx context.Context, number *big.Int) (*types.Block, error) {
	return n.inner.BlockByNumber(ctx, number)
}

func (n blockOnlyNode) TransactionReceipt(ctx context.Context, hash common.Hash) (*types.Receipt, error) {
	return n.inner.TransactionReceipt(ctx, hash)
}

// TestNewBundleRefusesANodeThatCannotReadTransactionsByHash proves the refusal
// fires rather than proving the fake has the method.
//
// Historical import reads every value it writes through
// eth_getTransactionByHash. A node without it fails every history page at run
// time instead of at startup, and a lane that fails forever is indistinguishable
// from a lane with nothing to do.
func TestNewBundleRefusesANodeThatCannotReadTransactionsByHash(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedRuntimeNetwork(t, db, uuid.New(), 1, models.ConfirmationPolicyModeCount)
	blockOnly := blockOnlyNode{inner: fixture.node}
	if _, byHash := any(blockOnly).(chainevm.TransactionRPC); byHash {
		t.Fatal("the block-only node answers by hash, so the refusal cannot be observed")
	}
	fixture.network.Node = blockOnly

	bundle, err := evmruntime.NewBundle(
		context.Background(), db, []evmruntime.Network{fixture.network}, testRuntimeConfig(),
	)
	if err == nil || bundle != nil || !errors.Is(err, evmruntime.ErrInvalidConfiguration) ||
		!strings.Contains(err.Error(), "eth_getTransactionByHash") {
		t.Fatalf("block-only node result = bundle:%v err:%v", bundle, err)
	}
	if calls := fixture.node.calls(); calls != (nodeCallSnapshot{}) {
		t.Fatalf("the refusal reached the RPC endpoint: %+v", calls)
	}
	assertRuntimeHasNoStartupWrites(t, db)

	// Gate, not wall: the identical network composes once its node can answer.
	fixture.network.Node = fixture.node
	bundle, err = evmruntime.NewBundle(
		context.Background(), db, []evmruntime.Network{fixture.network}, testRuntimeConfig(),
	)
	if err != nil || bundle == nil {
		t.Fatalf("by-hash capable node result = bundle:%v err:%v", bundle, err)
	}
}

// TestHistoryTaskTimeoutMustOutlastAnAttemptPlusItsShutdownBudget is R1's
// ordering rule at the composition that owns the number.
//
// The task Timeout cancels the context the attempt runs on. If it is not
// strictly greater than the attempt timeout plus the budget reserved for
// writing that attempt's outcome, the task deadline always wins and kills the
// attempt in the one state that records nothing.
func TestHistoryTaskTimeoutMustOutlastAnAttemptPlusItsShutdownBudget(t *testing.T) {
	base := testRuntimeConfig()
	sum := base.History.AttemptTimeout + base.History.ShutdownBudget

	// Config is resolved before any database or RPC call, so the refusals need
	// neither. Both boundary values and the shipped-default shape are refused.
	refused := []struct {
		name   string
		mutate func(*evmruntime.Config)
	}{
		{"exactly the sum", func(c *evmruntime.Config) { c.HistoryTaskTimeout = sum }},
		{"one nanosecond short", func(c *evmruntime.Config) { c.HistoryTaskTimeout = sum - time.Nanosecond }},
		{"a slice far shorter than an attempt", func(c *evmruntime.Config) { c.HistoryTaskTimeout = time.Millisecond }},
		{
			// The exact shape the other four chains ship: a 120s task timeout
			// against the 10m default attempt timeout.
			"the shipped 120s task timeout against the default attempt timeout",
			func(c *evmruntime.Config) {
				c.History = historybackfill.DefaultConfig()
				c.History.WorkerID = "runtime-test-" + uuid.NewString()
				c.HistoryTaskTimeout = 120 * time.Second
			},
		},
	}
	for _, test := range refused {
		t.Run(test.name, func(t *testing.T) {
			config := testRuntimeConfig()
			test.mutate(&config)
			bundle, err := evmruntime.NewBundle(
				context.Background(), new(gorm.DB), []evmruntime.Network{{}}, config,
			)
			if err == nil || bundle != nil || !errors.Is(err, evmruntime.ErrInvalidConfiguration) ||
				!strings.Contains(err.Error(), "history task timeout must exceed") {
				t.Fatalf("history task timeout result = bundle:%v err:%v", bundle, err)
			}
		})
	}

	// Gate-open, at the smallest admissible value and at the derived default.
	for _, timeout := range []time.Duration{sum + time.Nanosecond, 0} {
		t.Run(fmt.Sprintf("admits %s", timeout), func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			fixture := seedRuntimeNetwork(t, db, uuid.New(), 1, models.ConfirmationPolicyModeCount)
			config := testRuntimeConfig()
			config.HistoryTaskTimeout = timeout
			bundle, err := evmruntime.NewBundle(
				context.Background(), db, []evmruntime.Network{fixture.network}, config,
			)
			if err != nil || bundle == nil {
				t.Fatalf("admissible task timeout %s result = bundle:%v err:%v", timeout, bundle, err)
			}
			if err := bundle.Provision(context.Background()); err != nil {
				t.Fatalf("provision with task timeout %s: %v", timeout, err)
			}
			var historyTask *tasks.Task
			for index, task := range bundle.Tasks() {
				if task.Name == "canonical-evm-history-backfill" {
					historyTask = &bundle.Tasks()[index]
				}
			}
			if historyTask == nil {
				t.Fatal("provisioned runtime emitted no history task")
			}
			if historyTask.Timeout <= config.History.AttemptTimeout+config.History.ShutdownBudget {
				t.Fatalf("history task timeout %s does not outlast an attempt plus its budget",
					historyTask.Timeout)
			}
		})
	}
}

// seedRuntimeDepositWallet creates one ACTIVE deposit wallet the canonical
// cutover enrollment pass walks. assetRevision <= 0 means the wallet requested
// no assets at all, which is a deterministic enrollment failure no retry can
// change.
//
// It carries the history floor allocation records, because the two callers are
// about something else — an unprovable terminal verifier, and a drain that must
// not be starved by someone else's enrollment failure — and a wallet without one
// stops at the EVM adapter's floor refusal before it ever reaches either. The
// refusal itself is asserted where it belongs, over real composition, in
// TestExistingWalletsAreEnrolledByTheComposedHistoryTask/evm.
func seedRuntimeDepositWallet(
	t *testing.T,
	db *gorm.DB,
	blockchainID, assetID uuid.UUID,
	label string,
	index uint32,
	createdAt time.Time,
	assetRevision int64,
) uuid.UUID {
	t.Helper()
	var existingMeta *string
	if err := db.Raw(
		`SELECT id::text FROM wallet_meta WHERE blockchain_id = ?`, blockchainID,
	).Scan(&existingMeta).Error; err != nil {
		t.Fatalf("read wallet meta: %v", err)
	}
	metaID := uuid.Nil
	if existingMeta != nil {
		metaID = uuid.MustParse(*existingMeta)
	}
	if metaID == uuid.Nil {
		metaID = uuid.New()
		if err := db.Omit(clause.Associations).Create(&models.WalletMeta{
			ID: metaID, MainWallet: fmt.Sprintf("0x%040x", index+0x1000), BlockchainID: blockchainID,
		}).Error; err != nil {
			t.Fatalf("seed wallet meta: %v", err)
		}
	}
	walletID := uuid.New()
	address := fmt.Sprintf("0x%040x", index)
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metaID, Index: index,
		DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", index),
	}).Error; err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
	addressCopy, typeCopy := address, "evm_hex"
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, ProjectID: runtimeProjectID, BlockchainID: blockchainID,
		WalletID: &walletID, ExternalID: label + "-" + walletID.String(),
		RequestedAddressType: "evm_hex", ActualAddressType: &typeCopy, Address: &addressCopy,
		Status:            models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts:       5, RequestedBy: "runtime-test",
		CompletedAt: &createdAt, CreatedAt: createdAt, UpdatedAt: createdAt,
	}).Error; err != nil {
		t.Fatalf("seed deposit wallet: %v", err)
	}
	// The floor allocation records. No Go model carries the column, so it is
	// written the way allocation writes it — directly.
	if err := db.Exec(`
		UPDATE deposit_wallets SET history_floor_position = 0 WHERE id = ?
	`, walletID).Error; err != nil {
		t.Fatalf("record the allocated wallet's history floor: %v", err)
	}
	if assetRevision > 0 {
		if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
			DepositWalletID: walletID, BlockchainID: blockchainID, ChainAssetID: assetID,
			AllowlistRevision: assetRevision, CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("seed requested asset: %v", err)
		}
	}
	return walletID
}

// TestComposedHistoryTaskDrainsAlreadyCreatedJobsWhenAnEnrollmentFails is R1
// bullet 4 at the EVM composition, driven through the task the bundle emits.
//
// The composed task used to return the enrollment error before reaching the
// worker, so one wallet that could never be enrolled stopped every
// already-created job on every EVM network from being delivered a page — on
// every cycle, for as long as that wallet existed, with nothing anywhere
// reporting it.
func TestComposedHistoryTaskDrainsAlreadyCreatedJobsWhenAnEnrollmentFails(t *testing.T) {
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1, models.ConfirmationPolicyModeCount)
	bundle, err := evmruntime.NewBundle(ctx, db, []evmruntime.Network{fixture.network}, testRuntimeConfig())
	if err != nil {
		t.Fatalf("compose canonical EVM runtime: %v", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		t.Fatalf("provision canonical EVM runtime: %v", err)
	}

	// A deposit wallet may only request an asset that is admitted for deposits;
	// the schema enforces it, so the cutover fixture must be a real one.
	verified := int64(1)
	if err := db.Omit(clause.Associations).Create(&models.ChainAssetState{
		ChainAssetID: fixture.assetID, BlockchainID: blockchainID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 1,
		VerifiedPosition: &verified, Verification: datatypes.JSON([]byte(`{"test":true}`)),
	}).Error; err != nil {
		t.Fatalf("admit the native asset for deposits: %v", err)
	}

	// The job exists BEFORE the failing enrollment: this is work already in the
	// queue, not work the same pass created.
	base := time.Now().UTC().Add(-time.Hour)
	healthy := seedRuntimeDepositWallet(t, db, blockchainID, fixture.assetID, "healthy", 1, base.Add(time.Second), 1)
	enrolled, err := bundle.EnqueueExistingWallets(ctx, 5)
	if err != nil || enrolled.Processed != 1 {
		t.Fatalf("pre-cutover enrollment = %#v, %v", enrolled, err)
	}
	var pending int64
	if err := db.Raw(`
		SELECT COUNT(*) FROM history_backfill_jobs
		WHERE deposit_wallet_id = ? AND status = 'pending'
	`, healthy).Scan(&pending).Error; err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("already-created pending jobs = %d, want 1", pending)
	}

	// The poisoned wallet is OLDER, so the enrollment scan selects it first and
	// fails before it would ever reach another wallet.
	poisoned := seedRuntimeDepositWallet(t, db, blockchainID, fixture.assetID, "poisoned", 2, base, 0)

	var historyTask *tasks.Task
	emitted := bundle.Tasks()
	for index := range emitted {
		if emitted[index].Name == "canonical-evm-history-backfill" {
			historyTask = &emitted[index]
		}
	}
	if historyTask == nil {
		t.Fatal("provisioned runtime emitted no history task")
	}

	taskErr := historyTask.Do(ctx)
	if taskErr == nil || !strings.Contains(taskErr.Error(), "history_assets_unavailable") {
		t.Fatalf("history task error = %v, want the enrollment failure to stay visible", taskErr)
	}

	var job models.HistoryBackfillJob
	if err := db.First(&job, "deposit_wallet_id = ?", healthy).Error; err != nil {
		t.Fatalf("load the already-created job: %v", err)
	}
	if job.DeliveryCount != 1 || job.Status != models.HistoryBackfillJobStatusCompleted {
		t.Fatalf("already-created job = status:%s deliveries:%d; the enrollment failure starved the drain",
			job.Status, job.DeliveryCount)
	}
	var healthyStatus, poisonedStatus string
	if err := db.Raw(
		`SELECT history_sync_status FROM deposit_wallets WHERE id = ?`, healthy,
	).Scan(&healthyStatus).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Raw(
		`SELECT history_sync_status FROM deposit_wallets WHERE id = ?`, poisoned,
	).Scan(&poisonedStatus).Error; err != nil {
		t.Fatal(err)
	}
	if healthyStatus != "completed" {
		t.Fatalf("drained wallet history status = %q, want completed", healthyStatus)
	}
	if poisonedStatus != "failed" {
		t.Fatalf("poisoned wallet history status = %q, want a truthful terminal state", poisonedStatus)
	}
}

var runtimeProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

var (
	_ evmruntime.Node             = (*fakeNode)(nil)
	_ evmruntime.Node             = blockOnlyNode{}
	_ historyevm.Client           = (*fakeHistoryClient)(nil)
	_ historyevm.TerminalVerifier = (*fakeTerminalVerifier)(nil)
	_ chainevm.RPC                = (*fakeNode)(nil)
)
