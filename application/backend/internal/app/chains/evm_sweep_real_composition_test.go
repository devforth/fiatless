package chains

import (
	"context"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/sethvargo/go-envconfig"
)

// The mainnet consolidation refusal says the lane "cannot meet acceptance —
// real dynamic-EVM composition drops the signer data the lane derives from",
// and G3 lifts it "once its acceptance fixtures pass through real composition".
//
// Every sweep composition test before this one hands buildSweepWorker a
// dynamicSweepResolver map it built itself. evmSweepCompositionFixture says so
// in its own comment: "Handing the composition a mnemonic instead would be a
// state production cannot produce, and the lane would pass here while failing
// on a real dynamic network." That is honest about the substitution but it
// still leaves the claim untested in the one direction that matters — nothing
// compares the hand-built map against what addDynamic actually leaves behind.
// The XRPL fee defect was exactly this shape: fixtures had specified the right
// event for months while ingestion wrote something else, and no test compared
// them.
//
// So this drives the real path. addDynamic resolves the signer profile's
// mnemonic out of the environment, derives the main wallet, composes the sweep
// resolver while that secret is in scope, and then deliberately drops the
// mnemonic in the publish loop. Whether the resolver survives that drop, and
// whether buildSweepWorker can still compose a lane from it, is the whole of
// what the refusal asserts it cannot do.
func TestADynamicEVMNetworkSweepsWithWhatRealCompositionLeftBehind(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	nodeURL := evmCompositionNodeFor(t, dynamicProvisionChainID)
	indexerURL := evmCompositionIndexer(t)
	blockchainID := seedDynamicMetaNetwork(t, db, dynamicProvisionChainID)

	t.Setenv("DYNAMIC_PROVISION_MNEMONIC", dynamicTestMnemonic)
	t.Setenv("DYNAMIC_PROVISION_RPC_URL", nodeURL)
	t.Setenv("DYNAMIC_PROVISION_INDEXER_KEY", "dynamic-provision-test-key")

	chain := &evmChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(),
		Lookuper: envconfig.MapLookuper(map[string]string{
			"EVM_CANONICAL_ENABLED":           "true",
			"EVM_CANONICAL_TERMINAL_VERIFIER": "provider_boundary_block",
			// No ETHEREUM_* or BSC_* mnemonic: sweepKeyMaterial knows only those
			// two built-ins and returns "" for every other chain, so if the
			// dynamic resolver did not survive, the fallback cannot stand in and
			// the network is skipped for "no configured signer mnemonic".
			"EVM_SWEEP_ENABLED": "true",
			"EVM_SWEEP_POLICIES_JSON": "[" +
				validEVMSweepPolicyJSON(dynamicProvisionChainID, "native") + "]",
			// The sweep planner prices its transfers with the outbound fee model,
			// so a sweep-enabled chain must also be priced or it is skipped for a
			// reason that has nothing to do with the signer. The policies refuse to
			// resolve unless outbound is on, which is also the shape the refusal
			// describes: mainnet outbound is refused WITHOUT a consolidation lane,
			// so the two travel together.
			"EVM_OUTBOUND_ENABLED": "true",
			"EVM_OUTBOUND_POLICIES_JSON": "[" +
				validEVMOutboundPolicyJSON(dynamicProvisionChainID) + "]",
		}),
	}); err != nil {
		t.Fatalf("process EVM configuration: %v", err)
	}

	enabled, err := chain.Init(Deps{
		Context: context.Background(), Mode: config.ModeTestnet,
		DB: db, Repos: repositories.NewRepositories(db),
		DynamicEVMProfiles:         dynamicProvisionCatalog(t, indexerURL),
		DynamicEVMAdmissionTimeout: 10 * time.Second,
		DynamicEVMMaxNetworks:      8,
		DynamicEVMAllowPrivateRPC:  true,
	})
	if err != nil || !enabled {
		t.Fatalf("initialize a sweep-enabled dynamic-only EVM chain: enabled=%v err=%v",
			enabled, err)
	}
	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provision the dynamic network: %v", err)
	}

	// Produced by addDynamic, not assigned by this test. Without this the
	// assertions below would pass on an injected map exactly as the existing
	// fixtures do, and prove nothing new.
	resolver, ok := chain.dynamicSweepResolver[dynamicProvisionChainID]
	if !ok || resolver == nil {
		t.Fatalf("real composition left no sweep resolver for chain %d; "+
			"the publish loop dropped the signer the lane derives from",
			dynamicProvisionChainID)
	}

	worker, composed, err := chain.buildSweepWorker(
		context.Background(), realCompositionSweepFeePolicies())
	if err != nil {
		t.Fatalf("compose the sweep lane from real composition: %v", err)
	}
	if worker == nil {
		t.Fatal("sweep lane composed no worker on a sweep-enabled deployment")
	}
	if _, took := composed[blockchainID]; !took {
		t.Fatalf("the sweep lane skipped the only network it had (%s); "+
			"composed = %v", blockchainID, composed)
	}

	// Anti-vacuity, and the refusal's own claim stated as a test: the resolver
	// is what carries the lane. Remove exactly it, leave every other product of
	// real composition in place, and the same call must skip the network —
	// otherwise the assertion above would hold even if the signer were dropped.
	delete(chain.dynamicSweepResolver, dynamicProvisionChainID)
	chain.sweepAssetKeys = nil
	_, withoutResolver, err := chain.buildSweepWorker(
		context.Background(), realCompositionSweepFeePolicies())
	if err == nil {
		if _, took := withoutResolver[blockchainID]; took {
			t.Fatal("the lane composed the network with its sweep resolver removed: " +
				"the successful composition above does not depend on the signer " +
				"real composition produced")
		}
	}
}

// realCompositionSweepFeePolicies prices the dynamic network's transfers. The
// sweep planner reads the outbound fee model, so a missing entry skips the
// network for a reason that has nothing to do with the signer.
func realCompositionSweepFeePolicies() map[int64]evmoutbound.NetworkPolicy {
	return map[int64]evmoutbound.NetworkPolicy{
		dynamicProvisionChainID: {
			GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000,
			SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 10_000,
			FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 100_000,
			MaximumFeePerGasAtomic: big.NewInt(1_000),
			MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
		},
	}
}
