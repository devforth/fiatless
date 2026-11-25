package app

import (
	"math/big"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"fiatless/internal/app/chains"
	"fiatless/internal/evmoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A console-added network's fee policy, as Add EVM chain stages it with the network.
func stageFeePolicies(t *testing.T, admin *gorm.DB, chainIDs ...int64) {
	t.Helper()
	for _, chainID := range chainIDs {
		policy := evmoutbound.WithEstimationDefaults(
			1_000_000, big.NewInt(100_000_000_000), big.NewInt(1_000_000_000_000_000))
		if _, err := evmoutbound.WritePolicyRevision(admin, evmNetworkID(chainID), 0, policy,
			"test", "staged with the network"); err != nil {
			t.Fatalf("stage the fee policy of eip155:%d: %v", chainID, err)
		}
	}
}

// A network without a fee policy keeps its deposits: it scans and issues addresses, and only its payouts and sweeps,
// which the policy prices, stay off while the other network pays out. Nothing is left out, so nothing retries.
func TestAnEVMNetworkWithoutAFeePolicyKeepsItsDeposits(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID, misconfiguredEVMChainID)
	stageFeePolicies(t, admin, healthyEVMChainID)
	t.Setenv("EVM_OUTBOUND_ENABLED", "true")
	t.Setenv("EVM_SWEEP_ENABLED", "true")
	priced, unpriced := evmNetworkID(healthyEVMChainID), evmNetworkID(misconfiguredEVMChainID)

	// The first boot, then a restart that provisions both networks' existing checkpoints.
	for range 2 {
		application := composeApp(t)
		requireComposed(t, application, "Bitcoin", evmChainName)
		if len(application.ChainFailures) != 0 {
			t.Fatalf("ChainFailures = %v, want none: a network without a fee policy is not left out",
				application.ChainFailures)
		}
		evm := composedChain(t, application, evmChainName)
		want := []uuid.UUID{priced, unpriced}
		slices.SortFunc(want, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		if got := chains.EnabledBlockchainIDs([]chains.Chain{evm}); !slices.Equal(got, want) {
			t.Fatalf("EVM runs %v, want both networks %v", got, want)
		}
		for _, network := range want {
			if _, issuing := application.DepositWalletAddressTypes[network]; !issuing {
				t.Fatalf("%s composed but issues no deposit address", network)
			}
		}
		ceilings := chains.CollectPayoutCeilings(application.Chains)
		if _, paying := ceilings[priced]; !paying {
			t.Fatalf("the priced network has no payout lane: %v", ceilings)
		}
		if _, paying := ceilings[unpriced]; paying {
			t.Fatal("a network without a fee policy has a payout ceiling")
		}
		capabilities, err := chains.CollectPublicAssetCapabilities(application.Chains, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, capability := range capabilities {
			if !capability.DepositEnabled {
				t.Fatalf("deposits off: %+v", capability)
			}
			if capability.WithdrawalEnabled != (capability.NetworkID == priced) {
				t.Fatalf("payouts advertised %+v, want only on the priced network", capability)
			}
		}
		chainTask(t, application, evmChainName, "canonical-evm-withdrawal-broadcast")
		skipped := evm.(chains.SweepSkipReporter).SkippedSweeps()
		if len(skipped) != 1 || !strings.Contains(skipped[0], "eip155:80003") ||
			!strings.Contains(skipped[0], "no fee policy") {
			t.Fatalf("skipped sweeps = %q, want eip155:80003 named without its fee policy", skipped)
		}
		for _, chainID := range []int64{healthyEVMChainID, misconfiguredEVMChainID} {
			requireScans(t, application, admin, fixture.heads[chainID], evmNetworkID(chainID))
		}
	}
}

// A built-in network needs no configuration to pay out: its first start writes the compiled default as revision 1, and
// a restart writes nothing more.
func TestABuiltInEVMNetworkPaysOutUnderItsCompiledDefault(t *testing.T) {
	admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	fixture := newDynamicEVMFixture(t, admin)
	head := &atomic.Int64{}
	head.Store(100)
	t.Setenv("ETHEREUM_WALLET_MNEMONIC", compositionMnemonic)
	t.Setenv("ETHEREUM_NODE_URL", evmTestNode(t, sepoliaChainID, head))
	t.Setenv("ETHERSCAN_API_KEY", "app-indexer-key")
	t.Setenv("ETHERSCAN_BASE_URL", fixture.indexer)
	t.Setenv("EVM_OUTBOUND_ENABLED", "true")
	sepolia := evmNetworkID(sepoliaChainID)
	for range 2 {
		application := composeApp(t)
		requireComposed(t, application, "Bitcoin", evmChainName)
		ceiling, paying := chains.CollectPayoutCeilings(application.Chains)[sepolia]
		if !paying || ceiling.Fee.String() != "5000000000000000" {
			t.Fatalf("Sepolia's payout ceiling = %+v (%v), want the compiled 0.005 ETH", ceiling, paying)
		}
		var revisions []struct {
			Revision  int64
			CreatedBy string
			Gas       int64 `gorm:"column:maximum_gas_limit"`
		}
		if err := admin.Raw(`SELECT revision, created_by, maximum_gas_limit FROM evm_fee_policies
		                      WHERE blockchain_id = ?`, sepolia).Scan(&revisions).Error; err != nil {
			t.Fatal(err)
		}
		if len(revisions) != 1 || revisions[0].Revision != 1 || revisions[0].CreatedBy != "fiatless" ||
			revisions[0].Gas != 200_000 {
			t.Fatalf("Sepolia's revisions = %+v, want the compiled default alone", revisions)
		}
		requireScans(t, application, admin, head, sepolia)
	}
}
