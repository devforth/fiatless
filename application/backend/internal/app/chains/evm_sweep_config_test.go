package chains

import (
	"context"
	"os"
	"testing"

	"github.com/sethvargo/go-envconfig"

	"fiatless/internal/config"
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
	if defaults.Enabled || defaults.PollInterval != 0 {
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
	if !configured.Enabled || configured.PollInterval != 0 {
		t.Fatalf("unexpected EVM sweep overrides: %#v", configured)
	}
}

func validEVMSweepConfig() evmSweepConfig {
	return evmSweepConfig{Enabled: true}
}
