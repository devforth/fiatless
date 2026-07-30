package chains

import (
	"strings"
	"testing"

	"fiatless/internal/config"
)

// TestMainnetEVMConsolidationContainment pins the U0 refusal that keeps the EVM
// consolidation lane off mainnet (docs/V1-DEFINITION-OF-DONE.md).
//
// The lane composes and its fixtures pass, so nothing downstream of composition
// can catch this: the refusal has to be at startup, and it has to be before any
// wallet manager, custody binding, asset admission or task exists. That is what
// the nil registry asserts — Init creates it one statement after the gate.
//
// Delete this test in the commit that completes U4 and removes the refusal.
func TestMainnetEVMConsolidationContainment(t *testing.T) {
	// A configured built-in is what makes the positive probes meaningful: once
	// the gate opens, Init proceeds into real composition and fails at the next
	// genuine dependency instead of returning early with nothing done.
	newChain := func(sweepEnabled bool) *evmChain {
		sweep := evmSweepConfig{}
		if sweepEnabled {
			sweep = validEVMSweepConfig(
				"[" + validEVMSweepPolicyJSON(1, "native") + "]")
		}
		return &evmChain{cfg: evmConfig{
			EthereumMnemonic: "configured", CanonicalEnabled: true, Sweep: sweep,
		}}
	}
	const nextGateError = "create ethereum rpc client"

	t.Run("mainnet sweeping is refused before composition", func(t *testing.T) {
		chain := newChain(true)

		enabled, err := chain.Init(Deps{Mode: config.ModeMainnet})
		if enabled {
			t.Fatal("a refused mainnet consolidation still enabled the chain")
		}
		if err == nil {
			t.Fatal("mainnet EVM_SWEEP_ENABLED=true must refuse startup")
		}
		// EVM_OUTBOUND_ENABLED is named because refuseMainnetEVMOutboundWithoutSweep
		// answers "set EVM_SWEEP_ENABLED", which lands back here. An exit that names
		// only the sweep flag leaves the two refusals pointing at each other.
		for _, want := range []string{
			"refused on mainnet", "EVM_SWEEP_ENABLED", "EVM_OUTBOUND_ENABLED",
			// The unit that lifts this refusal. It was R4 under the plan G0-G9
			// replaced; an operator who follows a reference to a section that no
			// longer exists learns nothing.
			"G3", "V1-DEFINITION-OF-DONE",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("refusal %q does not name %q", err, want)
			}
		}
		if strings.Contains(err.Error(), nextGateError) {
			t.Fatalf("the refusal fired after composition began: %v", err)
		}
		if chain.registry != nil {
			t.Fatal("a refused mainnet consolidation reached EVM composition")
		}
		if len(chain.Tasks()) != 0 {
			t.Fatal("a refused mainnet consolidation still scheduled tasks")
		}
	})

	// Containment costs mainnet nothing it is entitled to. Deposit ingestion,
	// confirmation and the canonical runtime compose exactly as before; only the
	// consolidation lane is withheld.
	t.Run("mainnet deposit-only passes the gate", func(t *testing.T) {
		chain := newChain(false)

		_, err := chain.Init(Deps{Mode: config.ModeMainnet})
		if err == nil || !strings.Contains(err.Error(), nextGateError) {
			t.Fatalf("mainnet deposit-only must reach real composition, got %v", err)
		}
	})

	// And the gate is not stuck shut: the same enabled configuration off mainnet
	// composes the lane, which TestEVMSweepLaneStartsOnAFreshDeployment proves
	// end to end against a real database.
	t.Run("testnet sweeping passes the gate", func(t *testing.T) {
		chain := newChain(true)

		_, err := chain.Init(Deps{Mode: config.ModeTestnet})
		if err == nil || !strings.Contains(err.Error(), nextGateError) {
			t.Fatalf("testnet sweeping must reach real composition, got %v", err)
		}
		if strings.Contains(err.Error(), "refused on mainnet") {
			t.Fatalf("the mainnet containment fired off mainnet: %v", err)
		}
	})
}
