package chains

import (
	"strings"
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
)

// The refusal must precede any custody state; the nil registry proves it, since Init creates it right after the gate.
func TestMainnetEVMConsolidationContainment(t *testing.T) {
	// A configured built-in, so past the gate Init reaches real composition instead of returning early.
	newChain := func(sweepEnabled bool) *evmChain {
		sweep := evmSweepConfig{}
		if sweepEnabled {
			sweep = validEVMSweepConfig()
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
		// Names the outbound flag too, or the two mainnet refusals point at each other.
		for _, want := range []string{
			"refused on mainnet", "EVM_SWEEP_ENABLED", "EVM_OUTBOUND_ENABLED",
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

	// Past the gate the unreachable node leaves its network out, which is what reaching composition looks like.
	reachesComposition := func(t *testing.T, chain *evmChain, mode config.Mode) {
		t.Helper()
		db := testutil.NewPostgresDB(t)
		if _, err := chain.Init(Deps{Mode: mode, DB: db, Repos: repositories.NewRepositories(db)}); err != nil {
			t.Fatalf("Init refused: %v", err)
		}
		failures := chain.NetworkFailures()
		if len(failures) != 1 || !strings.Contains(failures[0].Error(), nextGateError) {
			t.Fatalf("%s must reach real composition, got %v", mode, failures)
		}
	}

	t.Run("mainnet deposit-only passes the gate", func(t *testing.T) {
		reachesComposition(t, newChain(false), config.ModeMainnet)
	})

	t.Run("testnet sweeping passes the gate", func(t *testing.T) {
		reachesComposition(t, newChain(true), config.ModeTestnet)
	})
}
