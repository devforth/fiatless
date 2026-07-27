package chains

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sethvargo/go-envconfig"

	"fiatless/internal/config"
)

func TestEVMSweepConfigEnvironmentDefaultsAndOverrides(t *testing.T) {
	keys := []string{
		"EVM_SWEEP_ENABLED", "EVM_SWEEP_POLICIES_JSON", "EVM_SWEEP_LEASE_DURATION",
		"EVM_SWEEP_POLL_INTERVAL", "EVM_SWEEP_PAGE_SIZE",
		"EVM_SWEEP_OBSERVATION_MAX_AGE", "EVM_SWEEP_REFERENCE_MAX_BLOCK_GAP",
		"EVM_SWEEP_PROVIDER_QUOTE_MAX_AGE",
	}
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
	if defaults.Enabled || defaults.PoliciesJSON != "" || defaults.LeaseDuration != 2*time.Minute ||
		defaults.PollInterval != 30*time.Second || defaults.PageSize != 250 ||
		defaults.ObservationMaxAge != 2*time.Minute || defaults.ReferenceMaxBlockGap != 12 ||
		defaults.ProviderQuoteMaxAge != 15*time.Second {
		t.Fatalf("unexpected EVM sweep defaults: %#v", defaults)
	}

	t.Setenv("EVM_SWEEP_ENABLED", "true")
	t.Setenv("EVM_SWEEP_POLICIES_JSON", "[]")
	t.Setenv("EVM_SWEEP_LEASE_DURATION", "3m")
	t.Setenv("EVM_SWEEP_POLL_INTERVAL", "45s")
	t.Setenv("EVM_SWEEP_PAGE_SIZE", "500")
	t.Setenv("EVM_SWEEP_OBSERVATION_MAX_AGE", "3m")
	t.Setenv("EVM_SWEEP_REFERENCE_MAX_BLOCK_GAP", "24")
	t.Setenv("EVM_SWEEP_PROVIDER_QUOTE_MAX_AGE", "30s")
	var configured evmSweepConfig
	if err := envconfig.Process(context.Background(), &configured); err != nil {
		t.Fatal(err)
	}
	if !configured.Enabled || configured.PoliciesJSON != "[]" ||
		configured.LeaseDuration != 3*time.Minute || configured.PollInterval != 45*time.Second ||
		configured.PageSize != 500 || configured.ObservationMaxAge != 3*time.Minute ||
		configured.ReferenceMaxBlockGap != 24 ||
		configured.ProviderQuoteMaxAge != 30*time.Second {
		t.Fatalf("unexpected EVM sweep overrides: %#v", configured)
	}
}

func TestEVMSweepConfigResolvesFreshnessOverrides(t *testing.T) {
	base := validEVMSweepPolicyJSON(1, "native")
	for name, suffix := range map[string]string{
		"all overrides": `,"observation_max_age":"3m","reference_max_block_gap":24,"provider_quote_max_age":"30s"}`,
		"nullable gap":  `,"reference_max_block_gap":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			raw := strings.TrimSuffix(base, "}") + suffix
			if _, enabled, err := validEVMSweepConfig("[" + raw + "]").resolve(); err != nil || !enabled {
				t.Fatalf("resolve freshness override: enabled=%t err=%v", enabled, err)
			}
		})
	}
}

func TestEVMSweepConfigRejectsUnsafeFreshness(t *testing.T) {
	policy := validEVMSweepPolicyJSON(1, "native")
	for name, mutate := range map[string]func(*evmSweepConfig){
		"short observation": func(config *evmSweepConfig) { config.ObservationMaxAge = 14 * time.Second },
		"long observation":  func(config *evmSweepConfig) { config.ObservationMaxAge = 10*time.Minute + time.Second },
		"zero block gap":    func(config *evmSweepConfig) { config.ReferenceMaxBlockGap = 0 },
		"large block gap":   func(config *evmSweepConfig) { config.ReferenceMaxBlockGap = 257 },
		"short quote":       func(config *evmSweepConfig) { config.ProviderQuoteMaxAge = time.Second - 1 },
		"long quote":        func(config *evmSweepConfig) { config.ProviderQuoteMaxAge = time.Minute + time.Second },
		"quote after observation": func(config *evmSweepConfig) {
			config.ObservationMaxAge = 15 * time.Second
			config.ProviderQuoteMaxAge = 16 * time.Second
		},
	} {
		t.Run(name, func(t *testing.T) {
			config := validEVMSweepConfig("[" + policy + "]")
			mutate(&config)
			if _, _, err := config.resolve(); err == nil {
				t.Fatal("expected unsafe global freshness to be rejected")
			}
		})
	}

	for name, suffix := range map[string]string{
		"non-string observation":  `,"observation_max_age":30}`,
		"null observation":        `,"observation_max_age":null}`,
		"invalid observation":     `,"observation_max_age":"soon"}`,
		"zero observation":        `,"observation_max_age":"0s"}`,
		"short observation":       `,"observation_max_age":"14s"}`,
		"long observation":        `,"observation_max_age":"10m1s"}`,
		"zero block gap":          `,"reference_max_block_gap":0}`,
		"large block gap":         `,"reference_max_block_gap":257}`,
		"non-integer block gap":   `,"reference_max_block_gap":"12"}`,
		"non-string quote":        `,"provider_quote_max_age":15}`,
		"null quote":              `,"provider_quote_max_age":null}`,
		"invalid quote":           `,"provider_quote_max_age":"soon"}`,
		"zero quote":              `,"provider_quote_max_age":"0s"}`,
		"short quote":             `,"provider_quote_max_age":"999ms"}`,
		"long quote":              `,"provider_quote_max_age":"1m1s"}`,
		"quote after observation": `,"observation_max_age":"15s","provider_quote_max_age":"16s"}`,
	} {
		t.Run("override "+name, func(t *testing.T) {
			raw := strings.TrimSuffix(policy, "}") + suffix
			if _, _, err := validEVMSweepConfig("[" + raw + "]").resolve(); err == nil {
				t.Fatal("expected unsafe freshness override to be rejected")
			}
		})
	}
}

func TestEVMSweepConfigResolvesStrictPolicies(t *testing.T) {
	config := validEVMSweepConfig("[" + validEVMSweepPolicyJSON(1, "native") + "," +
		validEVMSweepPolicyJSON(56, "evm:erc20:0x1111111111111111111111111111111111111111") + "]")
	if _, enabled, err := config.resolve(); err != nil || !enabled {
		t.Fatalf("resolve valid EVM sweep policy: enabled=%t err=%v", enabled, err)
	}

	for _, raw := range []string{"", "[]"} {
		disabled := validEVMSweepConfig(raw)
		disabled.Enabled = false
		if _, enabled, err := disabled.resolve(); err != nil || enabled {
			t.Fatalf("resolve disabled EVM sweep config: enabled=%t err=%v", enabled, err)
		}
	}
	withPolicy := validEVMSweepConfig("[" + validEVMSweepPolicyJSON(1, "native") + "]")
	withPolicy.Enabled = false
	if _, _, err := withPolicy.resolve(); err == nil {
		t.Fatal("expected policies while disabled to be rejected")
	}
}

func TestEVMSweepConfigRejectsUnsafeInput(t *testing.T) {
	valid := validEVMSweepPolicyJSON(1, "native")
	for name, raw := range map[string]string{
		"empty enabled":    "[]",
		"unknown field":    "[" + strings.Replace(valid, `"retain_amount":"0"`, `"retain_amount":"0","unknown":true`, 1) + "]",
		"duplicate field":  "[" + strings.Replace(valid, `"chain_id":1`, `"chain_id":1,"chain_id":1`, 1) + "]",
		"trailing":         "[" + valid + "] {}",
		"null":             "null",
		"duplicate policy": "[" + valid + "," + valid + "]",
		"noncanonical":     strings.Replace("["+valid+"]", `"minimum_sweep_amount":"0.01"`, `"minimum_sweep_amount":"0.010"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			config := validEVMSweepConfig(raw)
			if _, _, err := config.resolve(); err == nil {
				t.Fatal("expected unsafe EVM sweep config to be rejected")
			}
		})
	}

	for name, mutate := range map[string]func(*evmSweepConfig){
		"zero lease": func(config *evmSweepConfig) { config.LeaseDuration = 0 },
		"long lease": func(config *evmSweepConfig) { config.LeaseDuration = maximumEVMSweepLeaseDuration + time.Second },
		"zero poll":  func(config *evmSweepConfig) { config.PollInterval = 0 },
		"long poll":  func(config *evmSweepConfig) { config.PollInterval = maximumEVMSweepScheduleDuration + time.Second },
		"zero page":  func(config *evmSweepConfig) { config.PageSize = 0 },
		"large page": func(config *evmSweepConfig) { config.PageSize = maximumEVMSweepPageSize + 1 },
	} {
		t.Run(name, func(t *testing.T) {
			config := validEVMSweepConfig("[" + valid + "]")
			mutate(&config)
			if _, _, err := config.resolve(); err == nil {
				t.Fatal("expected unsafe EVM sweep bounds to be rejected")
			}
		})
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
		Sweep: validEVMSweepConfig("[" + validEVMSweepPolicyJSON(1, "native") + "]"),
	}}

	if _, err := chain.Init(Deps{Mode: config.ModeTestnet}); err == nil {
		t.Fatal("expected EVM sweeping without canonical ingestion to fail closed")
	} else if !strings.Contains(err.Error(), "requires EVM_CANONICAL_ENABLED=true") {
		t.Fatalf("unexpected enabled EVM sweeping error: %v", err)
	}
}

func TestEVMInitValidatesDisabledSweepConfigBeforeComposition(t *testing.T) {
	sweep := validEVMSweepConfig("[" + validEVMSweepPolicyJSON(1, "native") + "]")
	sweep.Enabled = false
	chain := &evmChain{cfg: evmConfig{
		EthereumMnemonic: "configured",
		Sweep:            sweep,
	}}

	enabled, err := chain.Init(Deps{Mode: config.ModeMainnet})
	if enabled {
		t.Fatal("invalid sweep configuration enabled EVM")
	}
	if err == nil || !strings.Contains(err.Error(),
		"resolve EVM sweep configuration: EVM sweep policies require EVM_SWEEP_ENABLED=true") {
		t.Fatalf("unexpected disabled EVM sweep error: %v", err)
	}
	if chain.registry != nil {
		t.Fatal("invalid sweep configuration reached EVM composition")
	}
}

func validEVMSweepConfig(policies string) evmSweepConfig {
	return evmSweepConfig{
		Enabled: true, PoliciesJSON: policies, LeaseDuration: 2 * time.Minute,
		PollInterval: 30 * time.Second, PageSize: 250,
		ObservationMaxAge: 2 * time.Minute, ReferenceMaxBlockGap: 12,
		ProviderQuoteMaxAge: 15 * time.Second,
	}
}

func validEVMSweepPolicyJSON(chainID int64, assetKey string) string {
	return fmt.Sprintf(
		`{"chain_id":%d,"asset_key":%q,"minimum_sweep_amount":"0.01","retain_amount":"0"}`,
		chainID, assetKey,
	)
}
