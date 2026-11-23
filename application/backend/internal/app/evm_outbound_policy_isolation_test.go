package app

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"fiatless/internal/app/chains"

	"github.com/google/uuid"
)

func outboundPolicies(chainIDs ...int64) string {
	policies := make([]string, 0, len(chainIDs))
	for _, chainID := range chainIDs {
		policies = append(policies, fmt.Sprintf(`{"chain_id":%d,"gas_headroom_bps":12000,"base_fee_headroom_bps":15000,`+
			`"slow_fee_multiplier_bps":10000,"normal_fee_multiplier_bps":12000,"fast_fee_multiplier_bps":15000,`+
			`"maximum_gas_limit":1000000,"maximum_fee_per_gas_atomic":"100000000000",`+
			`"maximum_total_fee_atomic":"1000000000000000"}`, chainID))
	}
	return "[" + strings.Join(policies, ",") + "]"
}

// A broken entry leaves out only its network; an unreadable document turns off payouts and sweeping, never deposits.
func TestABrokenOutboundPolicyLeavesTheOtherEVMNetworkPayingOut(t *testing.T) {
	entry := func(chainID int64) string {
		return strings.TrimSuffix(strings.TrimPrefix(outboundPolicies(chainID), "["), "]")
	}
	good, staged := entry(healthyEVMChainID), entry(misconfiguredEVMChainID)
	stagedID := fmt.Sprintf(`"chain_id":%d`, misconfiguredEVMChainID)
	missing := fmt.Sprintf("missing EVM outbound policy for chain ID %d", misconfiguredEVMChainID)
	for _, test := range []struct{ name, entry, reason string }{
		{"a fee the parser refuses", strings.Replace(staged, `"maximum_fee_per_gas_atomic":"100000000000"`,
			`"maximum_fee_per_gas_atomic":"abc"`, 1), "invalid maximum fee per gas"},
		{"a zero gas limit", strings.Replace(staged, `"maximum_gas_limit":1000000`, `"maximum_gas_limit":0`, 1),
			"invalid EVM outbound fee ceiling"},
		{"its chain_id left out", strings.Replace(staged, stagedID+",", "", 1), missing},
		{"its chain_id misspelled", strings.Replace(staged, `"chain_id"`, `"chainId"`, 1), missing},
		{"a field misspelled", strings.Replace(staged, `"gas_headroom_bps"`, `"gas_headroom"`, 1), missing},
		{"its chain_id a string", strings.Replace(staged, stagedID,
			fmt.Sprintf(`"chain_id":"%d"`, misconfiguredEVMChainID), 1), missing},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.entry == staged {
				t.Fatal("the case did not change the staged policy")
			}
			admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
			fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID, misconfiguredEVMChainID)
			t.Setenv("EVM_OUTBOUND_ENABLED", "true")
			t.Setenv("EVM_OUTBOUND_POLICIES_JSON", "["+good+","+test.entry+"]")
			application := composeApp(t)
			requireComposed(t, application, "Bitcoin", evmChainName)
			requireOnlyFailure(t, application, evmChainName,
				fmt.Sprintf("network eip155:%d", misconfiguredEVMChainID), test.reason)
			chainTask(t, application, evmChainName, "canonical-evm-withdrawal-broadcast")
			requireScans(t, application, admin, fixture.heads[healthyEVMChainID], evmNetworkID(healthyEVMChainID))
		})
	}

	t.Run("a trailing comma makes the document unreadable", func(t *testing.T) {
		admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
		fixture := newDynamicEVMFixture(t, admin, healthyEVMChainID, misconfiguredEVMChainID)
		t.Setenv("EVM_OUTBOUND_ENABLED", "true")
		t.Setenv("EVM_SWEEP_ENABLED", "true")
		t.Setenv("EVM_OUTBOUND_POLICIES_JSON", "["+good+","+staged+",]")
		application := composeApp(t)
		requireComposed(t, application, "Bitcoin", evmChainName)
		requireOnlyFailure(t, application, evmChainName, "EVM payouts and sweeping are off", "EVM_OUTBOUND_POLICIES_JSON")
		if _, err := application.PublicAPIStore(); err != nil {
			t.Fatalf("the public API store refused a deposit-only EVM chain: %v", err)
		}
		live := make([]string, 0, 2)
		for _, chainID := range []int64{healthyEVMChainID, misconfiguredEVMChainID} {
			requireScans(t, application, admin, fixture.heads[chainID], evmNetworkID(chainID))
			live = append(live, "canonical-evm-live-"+evmNetworkID(chainID).String())
		}
		requireScheduled(t, application, live, "-withdrawal-")
		// Bitcoin's lane, on by default on testnet, needs no EVM fee policy.
		for _, job := range application.Scheduler.Jobs() {
			if strings.HasPrefix(job.Name(), "canonical-evm-sweep-") {
				t.Fatalf("job %s sweeps without a fee policy", job.Name())
			}
		}
	})
}

// A network's policy problem leaves out that network alone; a policy for a network not running is ignored.
func TestAnOutboundPolicyProblemLeavesOnlyItsOwnEVMNetworkOut(t *testing.T) {
	for _, test := range []struct {
		name     string
		sepolia  bool
		staged   []int64
		undone   int64
		policies []int64
		composed []int64
		leftOut  int64
	}{
		{
			name:   "a staged network has no policy yet",
			staged: []int64{healthyEVMChainID, misconfiguredEVMChainID}, policies: []int64{healthyEVMChainID},
			composed: []int64{healthyEVMChainID}, leftOut: misconfiguredEVMChainID,
		},
		{
			name: "built-in Sepolia pays out and a network is staged without its policy", sepolia: true,
			staged: []int64{healthyEVMChainID}, policies: []int64{sepoliaChainID},
			composed: []int64{sepoliaChainID}, leftOut: healthyEVMChainID,
		},
		{
			name:   "a policy is added before its network is staged",
			staged: []int64{healthyEVMChainID}, policies: []int64{healthyEVMChainID, misconfiguredEVMChainID},
			composed: []int64{healthyEVMChainID},
		},
		{
			name:   "the runbook's undo keeps the network's policy",
			staged: []int64{healthyEVMChainID, misconfiguredEVMChainID}, undone: misconfiguredEVMChainID,
			policies: []int64{healthyEVMChainID, misconfiguredEVMChainID}, composed: []int64{healthyEVMChainID},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			admin := composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
			fixture := newDynamicEVMFixture(t, admin, test.staged...)
			if test.sepolia {
				head := &atomic.Int64{}
				head.Store(100)
				fixture.heads[sepoliaChainID] = head
				t.Setenv("ETHEREUM_WALLET_MNEMONIC", compositionMnemonic)
				t.Setenv("ETHEREUM_NODE_URL", evmTestNode(t, sepoliaChainID, head))
				t.Setenv("ETHERSCAN_API_KEY", "app-indexer-key")
				t.Setenv("ETHERSCAN_BASE_URL", fixture.indexer)
			}
			if test.undone != 0 {
				execAdmin(t, admin, `UPDATE chains SET is_active = false WHERE code = ?`, fmt.Sprintf("evm-%d", test.undone))
			}
			t.Setenv("EVM_OUTBOUND_ENABLED", "true")
			t.Setenv("EVM_OUTBOUND_POLICIES_JSON", outboundPolicies(test.policies...))

			want := make([]uuid.UUID, 0, len(test.composed))
			for _, chainID := range test.composed {
				want = append(want, evmNetworkID(chainID))
			}
			slices.SortFunc(want, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
			survivor := test.composed[0]
			// The first boot, then a restart that provisions the survivor's existing checkpoint.
			for range 2 {
				application := composeApp(t)
				requireComposed(t, application, "Bitcoin", evmChainName)
				if got := chains.EnabledBlockchainIDs([]chains.Chain{composedChain(t, application, evmChainName)}); !slices.Equal(got, want) {
					t.Fatalf("EVM runs %v, want %v", got, want)
				}
				chainTask(t, application, evmChainName, "canonical-evm-withdrawal-broadcast")
				if test.leftOut == 0 {
					if len(application.ChainFailures) != 0 {
						t.Fatalf("ChainFailures = %v, want none", application.ChainFailures)
					}
				} else {
					leftOut := evmNetworkID(test.leftOut)
					requireOnlyFailure(t, application, evmChainName, fmt.Sprintf("network eip155:%d", test.leftOut),
						fmt.Sprintf("missing EVM outbound policy for chain ID %d", test.leftOut))
					if checkpoints := countWhere(t, admin, "chain_sync_checkpoints", leftOut); checkpoints != 0 {
						t.Fatalf("the network left out has %d scanner checkpoints", checkpoints)
					}
					if _, issuing := application.DepositWalletAddressTypes[leftOut]; issuing {
						t.Fatal("the network left out still hands out deposit addresses nothing watches")
					}
				}
				if _, issuing := application.DepositWalletAddressTypes[evmNetworkID(survivor)]; !issuing {
					t.Fatalf("eip155:%d composed but issues no deposit address", survivor)
				}
				requireScans(t, application, admin, fixture.heads[survivor], evmNetworkID(survivor))
			}
		})
	}
}
