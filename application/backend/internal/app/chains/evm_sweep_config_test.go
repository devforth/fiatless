package chains

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sethvargo/go-envconfig"

	"fiatless/internal/config"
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

	// The decoded default; the process's own read turns an unset lane on (config.ReadSettings).
	var defaults evmSweepConfig
	if err := envconfig.Process(context.Background(), &defaults); err != nil {
		t.Fatal(err)
	}
	if defaults.Enabled || defaults.PollInterval != 30*time.Second {
		t.Fatalf("unexpected EVM sweep defaults: %#v", defaults)
	}
	var read evmSweepConfig
	if err := config.ReadSettings(context.Background(), &read); err != nil || !read.Enabled {
		t.Fatalf("the process's read left an unset EVM sweep lane off: %#v %v", read, err)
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

// The policies are read live (evmsweep's live policy tests); an enabled lane needs none to compose.
func TestSweepingWithNoPolicyIsTheDefaultNotARefusal(t *testing.T) {
	enabled, err := validEVMSweepConfig().resolve()
	if err != nil || !enabled {
		t.Fatalf("an enabled lane: enabled=%t err=%v", enabled, err)
	}
}

// Another replica may own the lane: switched off here, it composes nothing and refuses nothing.
func TestPoliciesWithThisReplicasSwitchOffAreNotAMistake(t *testing.T) {
	config := validEVMSweepConfig()
	config.Enabled = false
	enabled, err := config.resolve()
	if err != nil || enabled {
		t.Fatalf("a replica with its switch off: enabled=%t err=%v", enabled, err)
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
			_, err := config.resolve()
			if err == nil || !strings.Contains(err.Error(), "EVM_SWEEP_POLL_INTERVAL") {
				t.Fatalf("an unusable poll interval returned %v, want a refusal naming the variable", err)
			}
		})
	}
}

func validEVMSweepConfig() evmSweepConfig {
	return evmSweepConfig{Enabled: true, PollInterval: 30 * time.Second}
}
