package chains

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/models"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
)

func TestCanonicalEVMConfiguration(t *testing.T) {
	t.Run("mainnet refuses configured legacy networks", func(t *testing.T) {
		if err := requireCanonicalEVM(config.ModeMainnet, false, true); err == nil {
			t.Fatal("mainnet legacy EVM was admitted")
		}
	})

	t.Run("disabled EVM and non-mainnet remain compatible", func(t *testing.T) {
		for _, test := range []struct {
			mode       config.Mode
			canonical  bool
			hasNetwork bool
		}{
			{mode: config.ModeMainnet, canonical: false, hasNetwork: false},
			{mode: config.ModeMainnet, canonical: true, hasNetwork: true},
			{mode: config.ModeTestnet, canonical: false, hasNetwork: true},
		} {
			if err := requireCanonicalEVM(test.mode, test.canonical, test.hasNetwork); err != nil {
				t.Fatalf("requireCanonicalEVM(%q, %t, %t): %v", test.mode, test.canonical, test.hasNetwork, err)
			}
		}
	})
}

func TestEVMInitUsesInjectedProcessMode(t *testing.T) {
	tests := []struct {
		name    string
		envMode *string
	}{
		{name: "environment says testnet", envMode: modePtr("testnet")},
		{name: "environment is unset"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setOptionalEnv(t, "MODE", test.envMode)

			chain := &evmChain{}
			if err := envconfig.Process(context.Background(), chain.Config()); err != nil {
				t.Fatalf("process EVM config: %v", err)
			}
			// A configured built-in network makes the mainnet canonical gate run
			// before any database or RPC dependency is needed by this test.
			chain.cfg.EthereumMnemonic = "configured"
			_, err := chain.Init(Deps{Mode: config.ModeMainnet})
			if err == nil || !strings.Contains(err.Error(), "mainnet EVM requires") {
				t.Fatalf("Init error = %v; want mainnet canonical admission error", err)
			}
			if chain.cfg.Mode != config.ModeMainnet || chain.ethNetwork() != models.EthereumMainnet || chain.bscNetwork() != models.BSCMainnet {
				t.Fatalf("EVM composition mode = %q/%q/%q; want injected mainnet", chain.cfg.Mode, chain.ethNetwork(), chain.bscNetwork())
			}
		})
	}
}

func TestEVMInitRejectsUnvalidatedInjectedMode(t *testing.T) {
	chain := &evmChain{}
	if _, err := chain.Init(Deps{Mode: config.Mode("staging")}); err == nil {
		t.Fatal("EVM admitted an unvalidated injected process mode")
	}
}

func modePtr(value string) *string { return &value }

func setOptionalEnv(t *testing.T, key string, value *string) {
	t.Helper()
	previous, existed := os.LookupEnv(key)
	if value == nil {
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
	} else {
		if err := os.Setenv(key, *value); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv(key, previous)
			return
		}
		_ = os.Unsetenv(key)
	})
}

func TestCanonicalEVMTasksNeverFallBackBeforeProvision(t *testing.T) {
	chain := &evmChain{cfg: evmConfig{CanonicalEnabled: true}}
	if tasks := chain.Tasks(); tasks != nil {
		t.Fatalf("canonical tasks before provisioning = %#v; want nil", tasks)
	}
}

func TestValidateCanonicalEVMTasksIncludesOutboundWorkers(t *testing.T) {
	networkID := uuid.New()
	names := []string{
		"canonical-evm-live-" + networkID.String(),
		"canonical-evm-confirmation-" + networkID.String(),
		"canonical-evm-watchdog-" + networkID.String(),
		"canonical-evm-history-backfill",
		"canonical-evm-withdrawal-broadcast",
		"canonical-evm-withdrawal-settlement",
		"canonical-evm-withdrawal-recovery",
		"canonical-evm-withdrawal-reconciliation",
	}
	provided := make([]tasks.Task, 0, len(names))
	for _, name := range names {
		provided = append(provided, tasks.Task{Name: name})
	}
	if err := validateCanonicalEVMTasks([]uuid.UUID{networkID}, true, false, provided); err != nil {
		t.Fatalf("validate canonical EVM tasks: %v", err)
	}
	if err := validateCanonicalEVMTasks([]uuid.UUID{networkID}, true, false, provided[:len(provided)-1]); err == nil {
		t.Fatal("canonical EVM task validation admitted a missing withdrawal reconciliation worker")
	}
}

func TestEVMConfigLoadsCanonicalRuntimeSettings(t *testing.T) {
	t.Setenv("EVM_RUNTIME_OWNER", "operator-a")
	t.Setenv("EVM_MAX_REORG_DEPTH", "256")
	t.Setenv("EVM_SCANNER_POLL_INTERVAL", "20s")
	t.Setenv("EVM_LIVE_DRAIN_MAX_STEPS", "64")

	var cfg evmConfig
	if err := envconfig.Process(context.Background(), &cfg); err != nil {
		t.Fatalf("process EVM config: %v", err)
	}
	if cfg.CanonicalRuntime.Owner != "operator-a" || cfg.CanonicalRuntime.MaxReorgDepth != 256 {
		t.Fatalf("canonical runtime identity/bounds = %#v", cfg.CanonicalRuntime)
	}
	if cfg.CanonicalRuntime.Schedule.ScannerPollInterval != 20*time.Second ||
		cfg.CanonicalRuntime.Schedule.LiveDrainMaxSteps != 64 {
		t.Fatalf("canonical schedule = %#v", cfg.CanonicalRuntime.Schedule)
	}
	if !cfg.CanonicalRuntime.History.Enabled || cfg.CanonicalRuntime.History.PollPeriod != time.Second {
		t.Fatalf("canonical history defaults = %#v", cfg.CanonicalRuntime.History)
	}
}
