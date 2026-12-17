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

	eth_client "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/provisioning"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	historyevm "github.com/devforth/fiatless/application/backend/internal/historybackfill/evm"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/registry"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"
)

const evmSkippedSweepChainID int64 = 999

const evmCapabilityHead uint64 = 1_000

// The node, indexer and verifier are the only fakes; everything between them is production code.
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

func (n *evmCapabilityNode) TransactionByHash(
	context.Context, common.Hash,
) (*types.Transaction, bool, error) {
	return nil, false, errors.New("no transaction in this fixture's blocks")
}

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

// The bundle requires the history proof's state reader; nothing here runs a proof.
type evmCapabilityState struct{ historyevm.NodeStateReader }

// Ready() is private state no test can fake, so observing capabilities needs a provisioned bundle.
func provisionedEVMCapabilityBundle(
	t *testing.T, db *gorm.DB, networks map[int64]uuid.UUID,
) *evmruntime.Bundle {
	t.Helper()
	runtimeNetworks := make([]evmruntime.Network, 0, len(networks))
	for chainID, blockchainID := range networks {
		runtimeNetworks = append(runtimeNetworks, evmruntime.Network{
			BlockchainID: blockchainID, ChainID: chainID,
			NodeProvider: "evm-capability-test", Node: &evmCapabilityNode{chainID: chainID},
			State: evmCapabilityState{},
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

// Scope: the chain module is hand-assembled (Init cannot run two dynamic networks here); the bundle and sweep composition are real.
func TestThePublishedCapabilityDropsSweepingForASkippedNetwork(t *testing.T) {
	t.Parallel()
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
	// Policies on both networks: the skipped one must still not advertise sweeping.
	enterEVMNativeSweepPolicy(t, db, sweeping)
	enterEVMNativeSweepPolicy(t, db, skipped)

	chain := evmCapabilityChain(t, db, networks)
	worker, _, composed, err := chain.buildSweepLane(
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
			Mode:  config.ModeTestnet,
			Sweep: evmSweepConfig{},
		},
		// Provision sets it from the bundle before it composes the lanes.
		sweepReorgDepth: 64,
		deps:            Deps{DB: db},
		registry:        chainRegistry,
		dynamicRuntime:  dynamic,
		dynamicDepositKeys: map[int64]*evmoutbound.DepositKeys{
			evmSweepCompositionChainID: dynamicDepositKeysForTest(t, sweepManager),
		},
		// Only the sweeping network has one. The other is the unready network.
		canonicalRPC: map[int64]*eth_client.EthereumClient{
			evmSweepCompositionChainID: node,
		},
	}
}

func listPublishedEVMAssets(
	t *testing.T, db *gorm.DB, chain *evmChain,
) map[uuid.UUID]repositories.ExternalAssetRecord {
	t.Helper()
	capabilities, err := CollectPublicAssetCapabilities([]Chain{chain})
	if err != nil {
		t.Fatalf("collect the chain's public asset capabilities: %v", err)
	}
	store, err := repositories.NewSQLExternalAPIStore(db, EnabledBlockchainIDs([]Chain{chain}), nil, capabilities)
	if err != nil {
		t.Fatalf("construct the external API store: %v", err)
	}
	records, err := store.ListAssets(
		context.Background(), repositories.AssetListQuery{Limit: 100})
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
