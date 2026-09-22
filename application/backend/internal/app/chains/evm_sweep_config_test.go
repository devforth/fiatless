package chains

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"

	"fiatless/internal/config"
	"fiatless/internal/evmsweep"
	"fiatless/internal/tasks"
)

func TestEVMSweepConfigEnvironmentDefaultsAndOverrides(t *testing.T) {
	keys := []string{"EVM_SWEEP_ENABLED", "EVM_SWEEP_POLL_INTERVAL"}
	for _, key := range keys {
		value, present := os.LookupEnv(key)
		if present {
			t.Cleanup(func() { _ = os.Setenv(key, value) })
		} else {
			t.Cleanup(func() { _ = os.Unsetenv(key) })
		}
		_ = os.Unsetenv(key)
	}

	var defaults evmSweepConfig
	if err := envconfig.Process(context.Background(), &defaults); err != nil {
		t.Fatal(err)
	}
	if defaults.Enabled || defaults.PollInterval != 30*time.Second {
		t.Fatalf("unexpected EVM sweep defaults: %#v", defaults)
	}

	t.Setenv("EVM_SWEEP_ENABLED", "true")
	t.Setenv("EVM_SWEEP_POLL_INTERVAL", "45s")
	var configured evmSweepConfig
	if err := envconfig.Process(context.Background(), &configured); err != nil {
		t.Fatal(err)
	}
	if !configured.Enabled || configured.PollInterval != 45*time.Second {
		t.Fatalf("unexpected EVM sweep overrides: %#v", configured)
	}
}

// TestEVMInitRejectsSweepWithoutCanonicalIngestion pins the one configuration
// that would produce a lane which starts and consolidates nothing.
//
// The sweep planner reads confirmed balances from canonical ingestion and
// settlement links against canonical transactions. On the legacy indexer path
// neither table is written, so every selector matches nothing forever — which is
// indistinguishable from a lane with nothing to sweep.
func TestEVMInitRejectsSweepWithoutCanonicalIngestion(t *testing.T) {
	chain := &evmChain{cfg: evmConfig{
		Sweep: validEVMSweepConfig(),
	}}

	if _, err := chain.Init(Deps{Mode: config.ModeTestnet}); err == nil {
		t.Fatal("expected EVM sweeping without canonical ingestion to fail closed")
	} else if !strings.Contains(err.Error(), "requires EVM_CANONICAL_ENABLED=true") {
		t.Fatalf("unexpected enabled EVM sweeping error: %v", err)
	}
}

// No policies is the default, not a refusal.
func TestSweepingWithNoPolicyIsTheDefaultNotARefusal(t *testing.T) {
	set, enabled, err := validEVMSweepConfig().resolve(nil)
	if err != nil {
		t.Fatalf("an enabled lane with no policies was refused: %v", err)
	}
	if !enabled {
		t.Fatal("the lane reported itself off with the switch on")
	}
	if keys := set.EIP155AssetKeys(1); len(keys) != 0 {
		t.Fatalf("an empty policy set names %v", keys)
	}
}

// Another replica may run the sweeper, so policies with this switch off are fine.
func TestPoliciesWithThisReplicasSwitchOffAreNotAMistake(t *testing.T) {
	config := validEVMSweepConfig()
	config.Enabled = false
	set, enabled, err := config.resolve([]evmsweep.AssetPolicy{evmNativeSweepPolicy(1)})
	if err != nil {
		t.Fatalf("policies with this replica's switch off were refused: %v", err)
	}
	if enabled {
		t.Fatal("a replica with its switch off reported itself sweeping")
	}
	if keys := set.EIP155AssetKeys(1); len(keys) != 0 {
		t.Fatalf("a replica that does not sweep still carries policies %v", keys)
	}
}

func TestEVMSweepPoliciesFromTheDatabaseResolve(t *testing.T) {
	set, enabled, err := validEVMSweepConfig().resolve([]evmsweep.AssetPolicy{
		evmNativeSweepPolicy(1), evmNativeSweepPolicy(56),
	})
	if err != nil || !enabled {
		t.Fatalf("resolve: enabled=%t err=%v", enabled, err)
	}
	// Bound per network: each chain_id sees only its own policy.
	for _, chainID := range []int64{1, 56} {
		if keys := set.EIP155AssetKeys(chainID); len(keys) != 1 || keys[0] != "native" {
			t.Fatalf("chain %d resolved %v, want exactly its native policy", chainID, keys)
		}
	}
}

func TestEVMSweepRefusesAPollIntervalThatCannotWork(t *testing.T) {
	for name, interval := range map[string]time.Duration{
		"zero": 0,
		"long": tasks.MaximumPollInterval + time.Second,
	} {
		t.Run(name, func(t *testing.T) {
			config := validEVMSweepConfig()
			config.PollInterval = interval
			_, _, err := config.resolve(nil)
			if err == nil || !strings.Contains(err.Error(), "EVM_SWEEP_POLL_INTERVAL") {
				t.Fatalf("an unusable poll interval returned %v, want a refusal naming the variable", err)
			}
		})
	}
}

func validEVMSweepConfig() evmSweepConfig {
	return evmSweepConfig{Enabled: true, PollInterval: 30 * time.Second}
}

// evmNativeSweepPolicy is a native policy bound the way bindSweepPolicies binds
// one loaded from chain_sweep_policies.
func evmNativeSweepPolicy(chainID int64) evmsweep.AssetPolicy {
	return evmSweepPolicyChain.bindSweepPolicies(
		[]sweepPolicyRow{{AssetKey: "native", Minimum: "0.01", Retain: "0"}},
		map[uuid.UUID]sweepNetworkBinding{uuid.Nil: {ChainID: chainID}},
	)[0]
}
