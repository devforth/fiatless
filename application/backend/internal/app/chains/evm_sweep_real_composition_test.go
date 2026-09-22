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

// Real addDynamic, not a hand-built resolver map: the mnemonic is dropped before buildSweepWorker runs.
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
			// No built-in mnemonic, so the sweepKeyMaterial fallback cannot stand in for a lost resolver.
			"EVM_SWEEP_ENABLED": "true",
			// Sweeping prices with the outbound fee model; unpriced, the network is skipped for an unrelated reason.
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

	// Anti-vacuity: without the resolver, the same call must skip the network.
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
