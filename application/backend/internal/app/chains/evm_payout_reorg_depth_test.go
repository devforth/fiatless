package chains

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/sethvargo/go-envconfig"
)

// Payouts and sweep top-ups read nonce evidence below the depth the scanner follows, configured or defaulted.
func TestTheMoneyLanesReadNonceEvidenceBelowTheScannersReorgDepth(t *testing.T) {
	for name, tc := range map[string]struct {
		configured string
		want       uint64
	}{
		"the default":     {want: 128},
		"a configured 37": {configured: "37", want: 37},
	} {
		t.Run(name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			head := &atomic.Int64{}
			head.Store(100)
			nodeURL := evmCompositionNodeWithOracle(t, dynamicProvisionChainID, head, "0x")
			seedDynamicMetaNetwork(t, db, dynamicProvisionChainID)
			t.Setenv("DYNAMIC_PROVISION_MNEMONIC", dynamicTestMnemonic)
			t.Setenv("DYNAMIC_PROVISION_RPC_URL", nodeURL)
			t.Setenv("DYNAMIC_PROVISION_INDEXER_KEY", "dynamic-provision-test-key")
			environment := map[string]string{
				"EVM_CANONICAL_ENABLED":           "true",
				"EVM_CANONICAL_TERMINAL_VERIFIER": "provider_boundary_block",
				"EVM_SWEEP_ENABLED":               "true",
				"EVM_OUTBOUND_ENABLED":            "true",
				"EVM_OUTBOUND_POLICIES_JSON":      "[" + validEVMOutboundPolicyJSON(dynamicProvisionChainID) + "]",
			}
			if tc.configured != "" {
				environment["EVM_MAX_REORG_DEPTH"] = tc.configured
			}
			chain := &evmChain{}
			if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
				Target: chain.Config(), Lookuper: envconfig.MapLookuper(environment),
			}); err != nil {
				t.Fatalf("process EVM configuration: %v", err)
			}
			if enabled, err := chain.Init(Deps{
				Context: context.Background(), Mode: config.ModeTestnet,
				DB: db, Repos: repositories.NewRepositories(db),
				DynamicEVMProfiles:         dynamicProvisionCatalog(t, evmCompositionIndexer(t)),
				DynamicEVMAdmissionTimeout: 10 * time.Second,
				DynamicEVMMaxNetworks:      8,
				DynamicEVMAllowPrivateRPC:  true,
			}); err != nil || !enabled {
				t.Fatalf("initialize the EVM chain: enabled=%v err=%v", enabled, err)
			}
			if err := chain.Provision(context.Background()); err != nil {
				t.Fatalf("provision the dynamic network: %v", err)
			}
			if chain.withdrawalWorker == nil {
				t.Fatal("composed no payout lane")
			}
			if depth := chain.withdrawalWorker.ReorgDepth(); depth != tc.want {
				t.Fatalf("the payout lane reads nonce evidence below %d, want the scanner's %d", depth, tc.want)
			}
			if chain.sweepWorker == nil {
				t.Fatal("composed no sweep lane")
			}
			if depth := chain.sweepWorker.ReorgDepth(); depth != tc.want {
				t.Fatalf("the sweep lane adopts a treasury nonce below %d, want the scanner's %d", depth, tc.want)
			}
		})
	}
}
