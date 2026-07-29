package chains

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/evm/provisioning"
	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/config"
	"fiatless/internal/historybackfill"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	eth_client "fiatless/pkg/blockchains/ethereum/utils/client"
	"fiatless/pkg/registry"
	"fiatless/pkg/services/etherscan"
	keywallet "fiatless/pkg/wallet"
)

// evmSkippedSweepChainID is the second EVM network: it is a full member of the
// canonical runtime — scanned, confirmed, deposited into — and its
// consolidation lane is the one that does not compose.
const evmSkippedSweepChainID int64 = 999

// evmCapabilityHead is the validated head the fake node serves.
const evmCapabilityHead uint64 = 1_000

// ── The three boundaries a composition test may mock ────────────────────────
//
// Node RPC, the historical indexer, and the terminal verifier. Everything
// between them — the runtime bundle, its scanners, the sweep composition, the
// capability collector and the public store — is the production code under test.

type evmCapabilityNode struct{ chainID int64 }

func (n *evmCapabilityNode) ChainID(context.Context) (*big.Int, error) {
	return big.NewInt(n.chainID), nil
}

func (n *evmCapabilityNode) BlockNumber(context.Context) (uint64, error) {
	return evmCapabilityHead, nil
}

func (n *evmCapabilityNode) HeaderByNumber(
	_ context.Context, position *big.Int,
) (*types.Header, error) {
	requested := evmCapabilityHead
	if position != nil && position.Sign() >= 0 {
		requested = position.Uint64()
	}
	return evmCapabilityHeader(requested), nil
}

func (n *evmCapabilityNode) BlockByNumber(
	_ context.Context, position *big.Int,
) (*types.Block, error) {
	requested := evmCapabilityHead
	if position != nil && position.Sign() >= 0 {
		requested = position.Uint64()
	}
	return types.NewBlockWithHeader(evmCapabilityHeader(requested)), nil
}

func (n *evmCapabilityNode) TransactionReceipt(
	context.Context, common.Hash,
) (*types.Receipt, error) {
	return nil, errors.New("no transaction in this fixture's blocks")
}

// TransactionByHash is the historical importer's canonical evidence call. The
// runtime refuses a node without it, because history that cannot read the node
// would have to trust the indexer's amounts.
func (n *evmCapabilityNode) TransactionByHash(
	context.Context, common.Hash,
) (*types.Transaction, bool, error) {
	return nil, false, errors.New("no transaction in this fixture's blocks")
}

// evmCapabilityHeader is one deterministic chain: header N's parent is header
// N-1, so every hash the scanner anchors on is reproducible.
func evmCapabilityHeader(position uint64) *types.Header {
	header := &types.Header{
		Number:     new(big.Int).SetUint64(position),
		Time:       uint64(time.Now().Add(-time.Minute).Unix()),
		Difficulty: big.NewInt(0),
		GasLimit:   30_000_000,
		Extra:      []byte("fiatless-evm-capability-test"),
	}
	if position > 0 {
		parent := &types.Header{
			Number:     new(big.Int).SetUint64(position - 1),
			Difficulty: big.NewInt(0),
			GasLimit:   30_000_000,
			Extra:      []byte("fiatless-evm-capability-test"),
		}
		header.ParentHash = parent.Hash()
	}
	return header
}

// evmCapabilityIndexer is the bounded historical provider. Provisioning only
// admits it; it lists nothing here.
type evmCapabilityIndexer struct{}

func (evmCapabilityIndexer) ListNormalTransactions(
	context.Context, int64, string, int64, int64, int, int,
) ([]etherscan.Transaction, error) {
	return nil, nil
}

func (evmCapabilityIndexer) ListInternalTransactions(
	context.Context, int64, string, int64, int64, int, int,
) ([]etherscan.Transaction, error) {
	return nil, nil
}

func (evmCapabilityIndexer) ListERC20TransferLogs(
	context.Context, int64, string, string, bool, int64, int64, int, int,
) ([]etherscan.TransferLog, error) {
	return nil, nil
}

// evmCapabilityVerifier answers the coverage probe for the exact frozen
// boundary the scanner chose, which is what the real provider_boundary_block
// verifier does when the provider agrees with the node.
type evmCapabilityVerifier struct{}

func (evmCapabilityVerifier) Name() string { return "test_boundary" }

func (evmCapabilityVerifier) VerifyTerminal(
	_ context.Context, request historyevm.TerminalVerificationRequest,
) (historyevm.TerminalEvidence, error) {
	return historyevm.TerminalEvidence{
		Verifier: "test_boundary", Provider: request.Provider,
		ChainID: request.ChainID, IndexedThrough: request.FrozenPosition,
		BoundaryHash: request.FrozenBlockHash,
	}, nil
}

// provisionedEVMCapabilityBundle composes and provisions the REAL canonical EVM
// bundle over both networks, through evmruntime.NewBundle and Bundle.Provision.
//
// It is the bundle the published capability reads its network set from, and
// Ready() is private state no test can fake — so the only way to observe
// PublicAssetCapabilities at all is to provision one.
func provisionedEVMCapabilityBundle(
	t *testing.T, db *gorm.DB, networks map[int64]uuid.UUID,
) *evmruntime.Bundle {
	t.Helper()
	runtimeNetworks := make([]evmruntime.Network, 0, len(networks))
	for chainID, blockchainID := range networks {
		runtimeNetworks = append(runtimeNetworks, evmruntime.Network{
			BlockchainID: blockchainID, ChainID: chainID,
			NodeProvider: "evm-capability-test", Node: &evmCapabilityNode{chainID: chainID},
			History: evmCapabilityIndexer{}, TerminalVerifier: evmCapabilityVerifier{},
		})
	}
	bundle, err := evmruntime.NewBundle(context.Background(), db, runtimeNetworks,
		evmruntime.Config{
			Owner: "evm-capability-test", History: historybackfill.DefaultConfig(),
		})
	if err != nil {
		t.Fatalf("compose the canonical EVM runtime: %v", err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision the canonical EVM runtime: %v", err)
	}
	if !bundle.Ready() {
		t.Fatal("the provisioned canonical EVM bundle reports itself unready")
	}
	return bundle
}

// TestThePublishedCapabilityDropsSweepingForASkippedNetwork is R0 item 2 at the
// surface that item is about: what the API tells a merchant.
//
// One evmChain composes many networks and ONE sweep worker. buildSweepWorker
// deliberately skips a network whose lane cannot compose — a missing node
// client, fee policy or signer — so that one misconfigured dynamic chain does
// not stop the others consolidating. The published capability must follow that
// per-network survivor set, not the worker's existence: before it did,
// `c.sweepWorker != nil` advertised consolidation for exactly the networks whose
// lane does NOT exist, and nothing failed or logged, because the lane's own
// selectors never name them. The deposits simply accumulate.
//
// TestOneUnreadyNetworkDoesNotSuppressTheOthers asserts the composed set
// buildSweepWorker returns. This asserts the value that reaches the client, from
// a real provisioned runtime bundle through the same two calls NewRouter makes.
//
// SCOPE: the bundle is provisioned for real, and so is the sweep composition
// that produces the survivor set; the chain module is assembled as
// evm_sweep_composition_test.go assembles it, because this package cannot run
// evmChain.Init against two dynamic EVM networks. What is proved is the
// published mapping over real composed inputs, not that a startup produces them.
func TestThePublishedCapabilityDropsSweepingForASkippedNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	sweeping := seedDynamicBindingNetwork(t, db, evmSweepCompositionChainID)
	skipped := seedDynamicBindingNetwork(t, db, evmSkippedSweepChainID)
	networks := map[int64]uuid.UUID{
		evmSweepCompositionChainID: sweeping,
		evmSkippedSweepChainID:     skipped,
	}
	if err := provisioning.SeedEVMCanonical(
		context.Background(), db, []provisioning.Network{
			{BlockchainID: sweeping, ChainID: evmSweepCompositionChainID,
				NativeDecimals: 18, RequiredConfirmations: 12},
			{BlockchainID: skipped, ChainID: evmSkippedSweepChainID,
				NativeDecimals: 18, RequiredConfirmations: 12},
		}, "evm-capability-test"); err != nil {
		t.Fatalf("seed canonical EVM config: %v", err)
	}
	// The durable half of the intersection is OPEN on the skipped network: an
	// operator admitted its native asset for consolidation. Without this the
	// assertion below would pass on the persisted flag alone and prove nothing
	// about the runtime capability.
	if err := db.Exec(`
		UPDATE chain_asset_states SET sweep_enabled = true, updated_at = clock_timestamp()
		 WHERE blockchain_id = ?`, skipped).Error; err != nil {
		t.Fatalf("admit the skipped network's asset for consolidation: %v", err)
	}

	chain := evmCapabilityChain(t, db, networks)
	worker, composed, err := chain.buildSweepWorker(
		context.Background(), evmSweepCompositionFeePolicies())
	if err != nil {
		t.Fatalf("one unready network suppressed the whole sweep lane: %v", err)
	}
	if worker == nil {
		t.Fatal("no sweep worker composed although a ready network existed")
	}
	if _, ok := composed[skipped]; ok {
		t.Fatal("the fixture no longer skips a network, so it cannot prove what the " +
			"published capability does with one")
	}

	chain.bundle = provisionedEVMCapabilityBundle(t, db, networks)
	chain.sweepWorker = worker
	chain.sweepNetworkIDs = composed
	chain.assetRevisions = evmCapabilityRevisions(t, db, networks)

	published := listPublishedEVMAssets(t, db, chain)

	swept, listed := published[sweeping]
	if !listed {
		t.Fatalf("the network that composed a lane is missing from the listing")
	}
	if !swept.SweepEnabled {
		t.Fatal("the network whose consolidation lane actually composed is advertised " +
			"as not sweeping; every assertion below would then be vacuous")
	}

	unswept, listed := published[skipped]
	if !listed {
		t.Fatal("the skipped network is missing from the listing entirely; it is still " +
			"scanned and still takes deposits")
	}
	if unswept.SweepEnabled {
		t.Fatal("GET /api/v1/assets advertises consolidation for a network whose sweep " +
			"lane did not compose; its deposits accumulate unswept while the API says " +
			"they are being consolidated, and no selector in this process names it")
	}
	if !unswept.DepositEnabled {
		t.Fatal("the skipped network stopped advertising deposits too, which is a much " +
			"larger outage than the consolidation lane it is missing")
	}
}

// evmCapabilityChain assembles the chain module the way
// evm_sweep_composition_test.go does, for two dynamic networks. The second has
// no raw node client, which is one of the three reasons buildSweepWorker skips a
// network and the one TestOneUnreadyNetworkDoesNotSuppressTheOthers uses.
func evmCapabilityChain(
	t *testing.T, db *gorm.DB, networks map[int64]uuid.UUID,
) *evmChain {
	t.Helper()
	node, err := eth_client.NewRestrictedEthereumClient("http://127.0.0.1:1", 10, true)
	if err != nil {
		t.Fatalf("build node client: %v", err)
	}
	t.Cleanup(node.Close)

	generator := keywallet.NewBIP44KeyGenerator(dynamicTestMnemonic, "")
	chainRegistry := registry.NewRegistry()
	dynamic := make(map[int64]dynamicEVMRuntime, len(networks))
	for chainID, blockchainID := range networks {
		manager := &evmSweepResolverManager{
			blockchainID: blockchainID,
			wallet:       evmSweepResolverDerivedWallet(t, generator, 60, 0),
		}
		if err := chainRegistry.RegisterEVMManager(chainID, manager); err != nil {
			t.Fatalf("register EVM manager for chain %d: %v", chainID, err)
		}
		dynamic[chainID] = dynamicEVMRuntime{
			blockchainID: blockchainID, chainID: chainID,
			provider: "evm-capability-test", nativeDecimals: 18, slip44: 60,
		}
	}
	sweepManager, ok := chainRegistry.GetEVMManagers()[evmSweepCompositionChainID]
	if !ok {
		t.Fatal("the sweeping network was not registered")
	}
	return &evmChain{
		cfg: evmConfig{
			Mode:             config.ModeTestnet,
			CanonicalEnabled: true,
			Sweep: validEVMSweepConfig(
				"[" + validEVMSweepPolicyJSON(evmSweepCompositionChainID, "native") + "]"),
		},
		deps:           Deps{DB: db},
		registry:       chainRegistry,
		dynamicRuntime: dynamic,
		dynamicSweepResolver: map[int64]*registryEVMSweepSourceSignerResolver{
			evmSweepCompositionChainID: dynamicSweepResolverForTest(t, sweepManager),
		},
		// Only the sweeping network has one. The other is the unready network.
		canonicalRPC: map[int64]*eth_client.EthereumClient{
			evmSweepCompositionChainID: node,
		},
	}
}

// evmCapabilityRevisions reads the pinned revisions through the production
// helper Provision uses, so the capability names the revision the assets are
// actually at rather than a constant this fixture chose.
func evmCapabilityRevisions(
	t *testing.T, db *gorm.DB, networks map[int64]uuid.UUID,
) map[uuid.UUID]int64 {
	t.Helper()
	runtimeNetworks := make([]evmruntime.Network, 0, len(networks))
	for chainID, blockchainID := range networks {
		runtimeNetworks = append(runtimeNetworks, evmruntime.Network{
			BlockchainID: blockchainID, ChainID: chainID,
		})
	}
	revisions, err := evmAllowlistRevisions(context.Background(), db, runtimeNetworks)
	if err != nil {
		t.Fatalf("read the activated allowlist revisions: %v", err)
	}
	return revisions
}

// listPublishedEVMAssets returns the published native-asset record per network,
// built through the same two calls NewRouter makes.
func listPublishedEVMAssets(
	t *testing.T, db *gorm.DB, chain *evmChain,
) map[uuid.UUID]repositories.ExternalAssetRecord {
	t.Helper()
	capabilities, err := CollectPublicAssetCapabilities([]Chain{chain}, true)
	if err != nil {
		t.Fatalf("collect the chain's public asset capabilities: %v", err)
	}
	networkIDs := EnabledBlockchainIDs([]Chain{chain})
	addressTypes := make(map[uuid.UUID]string, len(networkIDs))
	for _, networkID := range networkIDs {
		addressTypes[networkID] = "evm_hex"
	}
	store, err := repositories.NewSQLExternalAPIStore(db, networkIDs, addressTypes, capabilities)
	if err != nil {
		t.Fatalf("construct the external API store: %v", err)
	}
	records, err := store.ListAssets(
		context.Background(), admissionProjectID, repositories.AssetListQuery{Limit: 100})
	if err != nil {
		t.Fatalf("list the published assets: %v", err)
	}
	published := make(map[uuid.UUID]repositories.ExternalAssetRecord, len(records))
	for _, record := range records {
		if record.Standard != models.AssetStandardNative {
			continue
		}
		published[record.NetworkID] = record
	}
	return published
}
