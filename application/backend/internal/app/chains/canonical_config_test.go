package chains

import (
	"context"
	"os"
	"strings"
	"testing"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/config"
	"fiatless/internal/models"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
)

func TestCanonicalEVMConfiguration(t *testing.T) {
	// Mode is no longer an input. The legacy generation a testnet deployment used
	// to fall back to is deleted, so a configured EVM network with canonical off
	// schedules no ingestion at all in either mode.
	t.Run("a configured network is refused without canonical ingestion", func(t *testing.T) {
		if err := requireCanonicalEVM(false, true); err == nil {
			t.Fatal("a configured EVM network was admitted without canonical ingestion")
		}
	})

	t.Run("optional networks and canonical mode are still admitted", func(t *testing.T) {
		// EVM's networks are themselves optional, so a process composing none of
		// them must not be refused for a chain it never runs. Both arms are also
		// what keeps the refusal above from being unconditional.
		for _, test := range []struct {
			canonical  bool
			hasNetwork bool
		}{
			{canonical: false, hasNetwork: false},
			{canonical: true, hasNetwork: true},
		} {
			if err := requireCanonicalEVM(test.canonical, test.hasNetwork); err != nil {
				t.Fatalf("requireCanonicalEVM(%t, %t): %v", test.canonical, test.hasNetwork, err)
			}
		}
	})
}

func TestEveryChainRefusesToStartWithoutCanonicalIngestion(t *testing.T) {
	// Before this change the testnet exemption let a chain boot on legacy
	// ingestion, so a testnet soak proved nothing about the mainnet path.
	// Both modes must now refuse identically.
	for _, mode := range []config.Mode{config.ModeTestnet, config.ModeMainnet} {
		for _, chain := range []string{"Bitcoin", "EVM", "Solana", "Tron", "XRPL"} {
			t.Run(string(mode)+"/"+chain, func(t *testing.T) {
				err := requireCanonical(chain, false, chain+"_CANONICAL_ENABLED")
				if err == nil {
					t.Fatalf("%s in %s mode accepted canonical=false; legacy "+
						"ingestion no longer exists, so this would schedule nothing", chain, mode)
				}
				if !strings.Contains(err.Error(), chain+"_CANONICAL_ENABLED") {
					t.Fatalf("refusal does not name the setting an operator must fix: %v", err)
				}
			})
		}
	}
}

func TestCanonicalEnabledIsAccepted(t *testing.T) {
	// Anti-vacuity: prove the refusal is conditional, not unconditional.
	if err := requireCanonical("EVM", true, "EVM_CANONICAL_ENABLED"); err != nil {
		t.Fatalf("canonical=true must be accepted: %v", err)
	}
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
			// A configured built-in network with canonical ingestion switched off
			// makes the canonical gate run before any database or RPC dependency
			// is needed by this test. Set explicitly because the flag now defaults
			// to true: env processing above would otherwise carry Init past this
			// gate and into a node dial.
			chain.cfg.EthereumMnemonic = "configured"
			chain.cfg.CanonicalEnabled = false
			_, err := chain.Init(Deps{Mode: config.ModeMainnet})
			if err == nil || !strings.Contains(err.Error(), "EVM_CANONICAL_ENABLED") {
				t.Fatalf("Init error = %v; want the canonical admission error", err)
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
	if err := validateCanonicalEVMTasks([]uuid.UUID{networkID}, true, nil, provided); err != nil {
		t.Fatalf("validate canonical EVM tasks: %v", err)
	}
	if err := validateCanonicalEVMTasks([]uuid.UUID{networkID}, true, nil, provided[:len(provided)-1]); err == nil {
		t.Fatal("canonical EVM task validation admitted a missing withdrawal reconciliation worker")
	}
}

func TestEVMConfigLoadsCanonicalRuntimeSettings(t *testing.T) {
	t.Setenv("EVM_MAX_REORG_DEPTH", "256")
	t.Setenv("EVM_HISTORY_MAXIMUM_ATTEMPTS", "7")

	var cfg evmConfig
	if err := envconfig.Process(context.Background(), &cfg); err != nil {
		t.Fatalf("process EVM config: %v", err)
	}
	if cfg.CanonicalRuntime.MaxReorgDepth != 256 || cfg.CanonicalRuntime.HistoryMaximumAttempts != 7 {
		t.Fatalf("canonical runtime bounds = %#v", cfg.CanonicalRuntime)
	}
	// The schedule and the owner are not environment knobs: the zero value is
	// what the runtime resolves to its defaults.
	if cfg.CanonicalRuntime.Owner != "" || cfg.CanonicalRuntime.Schedule != (runtimeconfig.ScheduleConfig{}) {
		t.Fatalf("canonical runtime loaded a schedule or owner from the environment: %#v", cfg.CanonicalRuntime)
	}
	if !cfg.CanonicalRuntime.History.Enabled {
		t.Fatalf("canonical history defaults = %#v", cfg.CanonicalRuntime.History)
	}
}
