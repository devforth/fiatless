package chains

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sethvargo/go-envconfig"
)

func TestEVMOutboundConfigEnvironmentDefaultsAndOverrides(t *testing.T) {
	keys := []string{
		"EVM_OUTBOUND_ENABLED", "EVM_OUTBOUND_POLICIES_JSON", "EVM_OUTBOUND_LEASE_DURATION",
		"EVM_OUTBOUND_OBSERVATION_TIMEOUT", "EVM_OUTBOUND_BROADCAST_TIMEOUT", "EVM_OUTBOUND_RETRY_DELAY",
		"EVM_OUTBOUND_BROADCAST_POLL_INTERVAL", "EVM_OUTBOUND_SETTLEMENT_POLL_INTERVAL",
		"EVM_OUTBOUND_RECOVERY_POLL_INTERVAL", "EVM_OUTBOUND_RECONCILIATION_POLL_INTERVAL",
	}
	unsetEVMOutboundEnvironment(t, keys)

	var defaults evmOutboundConfig
	if err := envconfig.Process(context.Background(), &defaults); err != nil {
		t.Fatalf("load EVM outbound defaults: %v", err)
	}
	if defaults.Enabled || defaults.PoliciesJSON != "" ||
		defaults.LeaseDuration != 2*time.Minute || defaults.ObservationTimeout != 30*time.Second ||
		defaults.BroadcastTimeout != 30*time.Second || defaults.RetryDelay != 15*time.Second ||
		defaults.BroadcastPollInterval != 10*time.Second || defaults.SettlementPollInterval != 15*time.Second ||
		defaults.RecoveryPollInterval != 30*time.Second || defaults.ReconciliationPollInterval != 10*time.Second {
		t.Fatalf("unexpected EVM outbound defaults: %#v", defaults)
	}

	overrides := map[string]string{
		"EVM_OUTBOUND_ENABLED":                      "true",
		"EVM_OUTBOUND_POLICIES_JSON":                "[]",
		"EVM_OUTBOUND_LEASE_DURATION":               "3m",
		"EVM_OUTBOUND_OBSERVATION_TIMEOUT":          "40s",
		"EVM_OUTBOUND_BROADCAST_TIMEOUT":            "45s",
		"EVM_OUTBOUND_RETRY_DELAY":                  "20s",
		"EVM_OUTBOUND_BROADCAST_POLL_INTERVAL":      "11s",
		"EVM_OUTBOUND_SETTLEMENT_POLL_INTERVAL":     "16s",
		"EVM_OUTBOUND_RECOVERY_POLL_INTERVAL":       "31s",
		"EVM_OUTBOUND_RECONCILIATION_POLL_INTERVAL": "12s",
	}
	for key, value := range overrides {
		t.Setenv(key, value)
	}
	var configured evmOutboundConfig
	if err := envconfig.Process(context.Background(), &configured); err != nil {
		t.Fatalf("load EVM outbound overrides: %v", err)
	}
	if !configured.Enabled || configured.PoliciesJSON != "[]" || configured.LeaseDuration != 3*time.Minute ||
		configured.ObservationTimeout != 40*time.Second || configured.BroadcastTimeout != 45*time.Second ||
		configured.RetryDelay != 20*time.Second || configured.BroadcastPollInterval != 11*time.Second ||
		configured.SettlementPollInterval != 16*time.Second || configured.RecoveryPollInterval != 31*time.Second ||
		configured.ReconciliationPollInterval != 12*time.Second {
		t.Fatalf("unexpected EVM outbound overrides: %#v", configured)
	}
}

func TestEVMOutboundConfigResolveExactPolicySet(t *testing.T) {
	config := validEVMOutboundConfig("[" + validEVMOutboundPolicyJSON(1) + "," + validEVMOutboundPolicyJSON(56) + "]")
	policies, enabled, err := config.resolve([]int64{56, 1})
	if err != nil {
		t.Fatalf("resolve EVM outbound config: %v", err)
	}
	if !enabled || len(policies) != 2 {
		t.Fatalf("resolved EVM outbound config = enabled=%t policies=%d", enabled, len(policies))
	}
	for _, chainID := range []int64{1, 56} {
		policy := policies[chainID]
		if policy.GasHeadroomBPS != 12_000 || policy.BaseFeeHeadroomBPS != 15_000 ||
			policy.SlowFeeMultiplierBPS != 10_000 || policy.NormalFeeMultiplierBPS != 12_000 ||
			policy.FastFeeMultiplierBPS != 15_000 || policy.MaximumGasLimit != 1_000_000 ||
			policy.MaximumFeePerGasAtomic.String() != "100000000000" ||
			policy.MaximumTotalFeeAtomic.String() != "1000000000000000" {
			t.Fatalf("chain %d policy = %#v", chainID, policy)
		}
	}

	for _, raw := range []string{"", "[]"} {
		disabled := validEVMOutboundConfig(raw)
		disabled.Enabled = false
		policies, enabled, err := disabled.resolve(nil)
		if err != nil || enabled || policies != nil {
			t.Fatalf("disabled config = %#v, %t, %v", policies, enabled, err)
		}
	}
}

func TestEVMOutboundConfigRejectsUnsafePolicyAndCoverage(t *testing.T) {
	valid := validEVMOutboundPolicyJSON(1)
	tests := []struct {
		name     string
		config   evmOutboundConfig
		chainIDs []int64
	}{
		{name: "enabled without runtime", config: validEVMOutboundConfig("[" + valid + "]")},
		{name: "disabled with policy", config: func() evmOutboundConfig {
			config := validEVMOutboundConfig("[" + valid + "]")
			config.Enabled = false
			return config
		}(), chainIDs: []int64{1}},
		{name: "unknown field", config: validEVMOutboundConfig(strings.Replace(valid, `"chain_id":1`, `"chain_id":1,"unknown":true`, 1)), chainIDs: []int64{1}},
		{name: "trailing value", config: validEVMOutboundConfig("[" + valid + "] {}"), chainIDs: []int64{1}},
		{name: "null instead of array", config: validEVMOutboundConfig("null"), chainIDs: []int64{1}},
		{name: "duplicate policy", config: validEVMOutboundConfig("[" + valid + "," + valid + "]"), chainIDs: []int64{1}},
		{name: "missing policy", config: validEVMOutboundConfig("[" + valid + "]"), chainIDs: []int64{1, 56}},
		{name: "extra policy", config: validEVMOutboundConfig("[" + valid + "," + validEVMOutboundPolicyJSON(56) + "]"), chainIDs: []int64{1}},
		{name: "invalid runtime chain", config: validEVMOutboundConfig("[" + valid + "]"), chainIDs: []int64{0}},
		{name: "duplicate runtime chain", config: validEVMOutboundConfig("[" + valid + "]"), chainIDs: []int64{1, 1}},
		{name: "noncanonical decimal", config: validEVMOutboundConfig(strings.Replace(valid, `"maximum_fee_per_gas_atomic":"100000000000"`, `"maximum_fee_per_gas_atomic":"0100000000000"`, 1)), chainIDs: []int64{1}},
		{name: "invalid multiplier", config: validEVMOutboundConfig(strings.Replace(valid, `"gas_headroom_bps":12000`, `"gas_headroom_bps":9999`, 1)), chainIDs: []int64{1}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, _, err := test.config.resolve(test.chainIDs); err == nil {
				t.Fatal("unsafe EVM outbound configuration was accepted")
			}
		})
	}
}

func TestEVMOutboundConfigRejectsDuplicateJSONMembers(t *testing.T) {
	valid := validEVMOutboundPolicyJSON(1)
	tests := []struct {
		name string
		json string
	}{
		{
			name: "chain ID",
			json: strings.Replace(valid, `"chain_id":1`, `"chain_id":1,"chain_id":1`, 1),
		},
		{
			name: "fee cap",
			json: strings.Replace(
				valid,
				`"maximum_fee_per_gas_atomic":"100000000000"`,
				`"maximum_fee_per_gas_atomic":"100000000000","maximum_fee_per_gas_atomic":"100000000000"`,
				1,
			),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := parseEVMOutboundPolicies("[" + test.json + "]"); err == nil ||
				!strings.Contains(err.Error(), "duplicate object member") {
				t.Fatalf("duplicate EVM outbound JSON member error = %v", err)
			}
		})
	}
}

func TestEVMOutboundConfigRejectsUnsafeDurations(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*evmOutboundConfig)
	}{
		{name: "zero lease", mutate: func(config *evmOutboundConfig) { config.LeaseDuration = 0 }},
		{name: "excessive lease", mutate: func(config *evmOutboundConfig) {
			config.LeaseDuration = maximumEVMOutboundLeaseDuration + time.Microsecond
		}},
		{name: "sub-microsecond timeout", mutate: func(config *evmOutboundConfig) { config.ObservationTimeout = time.Nanosecond }},
		{name: "excessive timeout", mutate: func(config *evmOutboundConfig) {
			config.BroadcastTimeout = maximumEVMOutboundOperationTimeout + time.Microsecond
		}},
		{name: "excessive schedule", mutate: func(config *evmOutboundConfig) {
			config.RetryDelay = maximumEVMOutboundScheduleDuration + time.Microsecond
		}},
		{name: "observation reaches lease", mutate: func(config *evmOutboundConfig) { config.ObservationTimeout = config.LeaseDuration }},
		{name: "broadcast reaches lease", mutate: func(config *evmOutboundConfig) { config.BroadcastTimeout = config.LeaseDuration }},
		{name: "combined timeouts reach lease", mutate: func(config *evmOutboundConfig) {
			config.ObservationTimeout = time.Minute
			config.BroadcastTimeout = time.Minute
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := validEVMOutboundConfig("[" + validEVMOutboundPolicyJSON(1) + "]")
			test.mutate(&config)
			if _, _, err := config.resolve([]int64{1}); err == nil {
				t.Fatal("unsafe EVM outbound duration was accepted")
			}
		})
	}
}

func validEVMOutboundConfig(policies string) evmOutboundConfig {
	return evmOutboundConfig{
		Enabled: true, PoliciesJSON: policies,
		LeaseDuration: 2 * time.Minute, ObservationTimeout: 30 * time.Second,
		BroadcastTimeout: 30 * time.Second, RetryDelay: 15 * time.Second,
		BroadcastPollInterval: 10 * time.Second, SettlementPollInterval: 15 * time.Second,
		RecoveryPollInterval: 30 * time.Second, ReconciliationPollInterval: 10 * time.Second,
	}
}

func validEVMOutboundPolicyJSON(chainID int64) string {
	return fmt.Sprintf(`{"chain_id":%d,"gas_headroom_bps":12000,"base_fee_headroom_bps":15000,"slow_fee_multiplier_bps":10000,"normal_fee_multiplier_bps":12000,"fast_fee_multiplier_bps":15000,"maximum_gas_limit":1000000,"maximum_fee_per_gas_atomic":"100000000000","maximum_total_fee_atomic":"1000000000000000"}`, chainID)
}

func unsetEVMOutboundEnvironment(t *testing.T, keys []string) {
	t.Helper()
	for _, key := range keys {
		value, existed := os.LookupEnv(key)
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
		t.Cleanup(func() {
			if existed {
				_ = os.Setenv(key, value)
				return
			}
			_ = os.Unsetenv(key)
		})
	}
}
