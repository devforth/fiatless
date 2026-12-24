package chains

import (
	"context"
	"os"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/sethvargo/go-envconfig"
)

func TestEVMInitUsesInjectedProcessMode(t *testing.T) {
	tests := []struct {
		name    string
		envMode *string
	}{
		{name: "environment says testnet", envMode: new("testnet")},
		{name: "environment is unset"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setOptionalEnv(t, "MODE", test.envMode)

			chain := &evmChain{}
			if err := envconfig.Process(context.Background(), chain.Config()); err != nil {
				t.Fatalf("process EVM config: %v", err)
			}
			// Init's first step, which every later one resolves its networks through.
			if err := chain.ApplyProcessMode(config.ModeMainnet); err != nil {
				t.Fatalf("apply the injected mode: %v", err)
			}
			if chain.cfg.Mode != config.ModeMainnet || chain.ethNetwork() != models.EthereumMainnet || chain.bscNetwork() != models.BSCMainnet {
				t.Fatalf("EVM composition mode = %q/%q/%q; want injected mainnet", chain.cfg.Mode, chain.ethNetwork(), chain.bscNetwork())
			}
		})
	}
}

func TestEVMInitRejectsUnvalidatedInjectedMode(t *testing.T) {
	t.Parallel()
	chain := &evmChain{}
	if _, err := chain.Init(Deps{Mode: config.Mode("staging")}); err == nil {
		t.Fatal("EVM admitted an unvalidated injected process mode")
	}
}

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
	t.Parallel()
	chain := &evmChain{}
	if tasks := chain.Tasks(); tasks != nil {
		t.Fatalf("canonical tasks before provisioning = %#v; want nil", tasks)
	}
}

func TestEVMConfigLoadsCanonicalRuntimeSettings(t *testing.T) {
	t.Setenv("EVM_MAX_REORG_DEPTH", "256")

	var cfg evmConfig
	if err := envconfig.Process(context.Background(), &cfg); err != nil {
		t.Fatalf("process EVM config: %v", err)
	}
	if cfg.CanonicalRuntime.MaxReorgDepth != 256 {
		t.Fatalf("canonical runtime bounds = %#v", cfg.CanonicalRuntime)
	}
	if cfg.CanonicalRuntime.Owner != "" || cfg.CanonicalRuntime.Schedule != (runtimeconfig.ScheduleConfig{}) {
		t.Fatalf("canonical runtime loaded a schedule or owner from the environment: %#v", cfg.CanonicalRuntime)
	}
}
