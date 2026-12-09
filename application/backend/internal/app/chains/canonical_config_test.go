package chains

import (
	"context"
	"os"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
)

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
	t.Parallel()
	chain := &evmChain{}
	if tasks := chain.Tasks(); tasks != nil {
		t.Fatalf("canonical tasks before provisioning = %#v; want nil", tasks)
	}
}

func TestValidateCanonicalEVMTasksIncludesOutboundWorkers(t *testing.T) {
	t.Parallel()
	networkID := uuid.New()
	names := []string{
		"canonical-evm-live-" + networkID.String(),
		"canonical-evm-confirmation-" + networkID.String(),
		"canonical-evm-watchdog-" + networkID.String(),
		"canonical-evm-custody-evaluation-" + networkID.String(),
		"canonical-evm-retention-" + networkID.String(),
		"canonical-evm-treasury-custody-" + networkID.String(),
		"deposit-reconciliation-" + networkID.String(),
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
	if err := validateCanonicalEVMTasks([]uuid.UUID{networkID}, true, nil, provided); err != nil {
		t.Fatalf("validate canonical EVM tasks: %v", err)
	}
	if err := validateCanonicalEVMTasks([]uuid.UUID{networkID}, true, nil, provided[:len(provided)-1]); err == nil {
		t.Fatal("canonical EVM task validation admitted a missing withdrawal reconciliation worker")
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
