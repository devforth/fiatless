package chains

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sethvargo/go-envconfig"

	"fiatless/internal/tasks"
)

func TestEVMOutboundConfigEnvironmentDefaultsAndOverrides(t *testing.T) {
	keys := []string{"EVM_OUTBOUND_ENABLED", "EVM_OUTBOUND_POLICIES_JSON", "EVM_OUTBOUND_POLL_INTERVAL"}
	unsetEVMOutboundEnvironment(t, keys)

	var defaults evmOutboundConfig
	if err := envconfig.Process(context.Background(), &defaults); err != nil {
		t.Fatalf("load EVM outbound defaults: %v", err)
	}
	if defaults.Enabled || defaults.PoliciesJSON != "" || defaults.PollInterval != 30*time.Second {
		t.Fatalf("unexpected EVM outbound defaults: %#v", defaults)
	}

	overrides := map[string]string{
		"EVM_OUTBOUND_ENABLED":       "true",
		"EVM_OUTBOUND_POLICIES_JSON": "[]",
		"EVM_OUTBOUND_POLL_INTERVAL": "11s",
	}
	for key, value := range overrides {
		t.Setenv(key, value)
	}
	var configured evmOutboundConfig
	if err := envconfig.Process(context.Background(), &configured); err != nil {
		t.Fatalf("load EVM outbound overrides: %v", err)
	}
	if !configured.Enabled || configured.PoliciesJSON != "[]" || configured.PollInterval != 11*time.Second {
		t.Fatalf("unexpected EVM outbound overrides: %#v", configured)
	}
}

func TestEVMOutboundConfigResolveExactPolicySet(t *testing.T) {
	config := validEVMOutboundConfig("[" + validEVMOutboundPolicyJSON(1) + "," + validEVMOutboundPolicyJSON(56) + "]")
	policies, enabled, refused, err := config.resolve([]int64{56, 1})
	if err != nil {
		t.Fatalf("resolve EVM outbound config: %v", err)
	}
	if !enabled || len(policies) != 2 || len(refused) != 0 {
		t.Fatalf("resolved EVM outbound config = enabled=%t policies=%d refused=%v", enabled, len(policies), refused)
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
		policies, enabled, refused, err := disabled.resolve(nil)
		if err != nil || enabled || policies != nil || refused != nil {
			t.Fatalf("disabled config = %#v, %t, %v, %v", policies, enabled, refused, err)
		}
	}
}

func TestEVMOutboundConfigRejectsUnsafePolicyAndCoverage(t *testing.T) {
	valid := validEVMOutboundPolicyJSON(1)
	tests := []struct {
		name     string
		config   evmOutboundConfig
		chainIDs []int64
		reason   string
	}{
		{name: "enabled without runtime", config: validEVMOutboundConfig("[" + valid + "]"),
			reason: "requires at least one runtime chain"},
		{name: "disabled with policy", config: func() evmOutboundConfig {
			config := validEVMOutboundConfig("[" + valid + "]")
			config.Enabled = false
			return config
		}(), chainIDs: []int64{1}, reason: "require EVM_OUTBOUND_ENABLED=true"},
		{name: "invalid runtime chain", config: validEVMOutboundConfig("[" + valid + "]"), chainIDs: []int64{0},
			reason: "runtime chain IDs must be positive"},
		{name: "duplicate runtime chain", config: validEVMOutboundConfig("[" + valid + "]"), chainIDs: []int64{1, 1},
			reason: "duplicate EVM outbound runtime chain ID 1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, _, err := test.config.resolve(test.chainIDs)
			if err == nil || !strings.Contains(err.Error(), test.reason) || errors.Is(err, errEVMOutboundPoliciesUnreadable) {
				t.Fatalf("resolve = %v, want the refusal %q", err, test.reason)
			}
		})
	}
}

// Unreadable as a whole, the document turns payouts off; which network each entry meant is unknowable.
func TestAnUnreadableEVMOutboundPolicyDocumentTurnsOffPayoutsOnly(t *testing.T) {
	valid := validEVMOutboundPolicyJSON(1)
	for name, raw := range map[string]string{
		"a trailing comma":      "[" + valid + ",]",
		"a trailing value":      "[" + valid + "] {}",
		"null instead of array": "null",
		"an object":             valid,
	} {
		t.Run(name, func(t *testing.T) {
			policies, enabled, refused, err := validEVMOutboundConfig(raw).resolve([]int64{1})
			if !errors.Is(err, errEVMOutboundPoliciesUnreadable) || enabled || policies != nil || refused != nil {
				t.Fatalf("resolve = %v, %t, %v, %v; want payouts off for an unreadable document", policies, enabled, refused, err)
			}
		})
	}
}

// A policy problem refuses its own network, never the others; a policy for no runtime chain is ignored.
func TestEVMOutboundConfigRefusesOnlyTheNetworkWhosePolicyIsWrong(t *testing.T) {
	valid1, valid56 := validEVMOutboundPolicyJSON(1), validEVMOutboundPolicyJSON(56)
	for _, test := range []struct {
		name, policies, reason string
	}{
		{"missing", "[" + valid1 + "]", "missing EVM outbound policy for chain ID 56"},
		{"duplicate", "[" + valid1 + "," + valid56 + "," + valid56 + "]", "duplicate EVM outbound policy for chain ID 56"},
		{"noncanonical decimal", "[" + valid1 + "," + strings.Replace(valid56,
			`"maximum_fee_per_gas_atomic":"100000000000"`, `"maximum_fee_per_gas_atomic":"0100000000000"`, 1) + "]",
			"validate EVM outbound policy for chain ID 56"},
		{"invalid multiplier", "[" + valid1 + "," + strings.Replace(valid56,
			`"gas_headroom_bps":12000`, `"gas_headroom_bps":9999`, 1) + "]",
			"validate EVM outbound policy for chain ID 56"},
		// An entry that does not decode, or names no valid chain, is skipped: its network has no policy.
		{"its chain_id left out", "[" + valid1 + "," + strings.Replace(valid56, `"chain_id":56,`, "", 1) + "]",
			"missing EVM outbound policy for chain ID 56"},
		{"its chain_id misspelled", "[" + valid1 + "," + strings.Replace(valid56, `"chain_id"`, `"chainId"`, 1) + "]",
			"missing EVM outbound policy for chain ID 56"},
		{"its chain_id a string", "[" + valid1 + "," + strings.Replace(valid56, `"chain_id":56`, `"chain_id":"56"`, 1) + "]",
			"missing EVM outbound policy for chain ID 56"},
		{"its chain_id negative", "[" + valid1 + "," + strings.Replace(valid56, `"chain_id":56`, `"chain_id":-56`, 1) + "]",
			"missing EVM outbound policy for chain ID 56"},
		{"a field misspelled", "[" + valid1 + "," + strings.Replace(valid56, `"gas_headroom_bps"`, `"gas_headroom"`, 1) + "]",
			"missing EVM outbound policy for chain ID 56"},
		{"a duplicate member", "[" + valid1 + "," + strings.Replace(valid56,
			`"maximum_gas_limit":1000000`, `"maximum_gas_limit":1000000,"maximum_gas_limit":1`, 1) + "]",
			"missing EVM outbound policy for chain ID 56"},
		{"an entry that is not an object", "[" + valid1 + ",null,56]", "missing EVM outbound policy for chain ID 56"},
	} {
		t.Run(test.name, func(t *testing.T) {
			policies, enabled, refused, err := validEVMOutboundConfig(test.policies).resolve([]int64{1, 56})
			if err != nil || !enabled {
				t.Fatalf("resolve = enabled %t, %v; want only chain 56 refused", enabled, err)
			}
			if len(refused) != 1 || refused[56] == nil || !strings.Contains(refused[56].Error(), test.reason) {
				t.Fatalf("refused = %v, want chain 56 alone for %q", refused, test.reason)
			}
			if _, kept := policies[1]; !kept || len(policies) != 1 {
				t.Fatalf("policies = %v, want chain 1's alone", policies)
			}
		})
	}
	t.Run("a policy for no runtime chain", func(t *testing.T) {
		policies, enabled, refused, err := validEVMOutboundConfig(
			"[" + valid1 + "," + validEVMOutboundPolicyJSON(80003) + "]").resolve([]int64{1})
		if err != nil || !enabled || len(refused) != 0 || len(policies) != 1 {
			t.Fatalf("resolve = %v, %t, %v, %v; want the extra policy ignored", policies, enabled, refused, err)
		}
	})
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
			if _, err := parseEVMOutboundPolicy(json.RawMessage(test.json)); err == nil ||
				!strings.Contains(err.Error(), "duplicate object member") {
				t.Fatalf("duplicate EVM outbound JSON member error = %v", err)
			}
			if entries, err := parseEVMOutboundPolicies("[" + test.json + "]"); err != nil || len(entries) != 0 {
				t.Fatalf("parse = %v, %v; want the entry skipped", entries, err)
			}
		})
	}
}

// Skipped like any entry that does not decode, never carried as a policy for chain 0.
func TestAnEVMOutboundPolicyWithoutAValidChainIDIsSkipped(t *testing.T) {
	valid := validEVMOutboundPolicyJSON(56)
	for name, entry := range map[string]string{
		"left out": strings.Replace(valid, `"chain_id":56,`, "", 1),
		"zero":     strings.Replace(valid, `"chain_id":56`, `"chain_id":0`, 1),
		"negative": strings.Replace(valid, `"chain_id":56`, `"chain_id":-56`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if entry == valid {
				t.Fatal("the case did not change the policy")
			}
			if entries, err := parseEVMOutboundPolicies("[" + entry + "]"); err != nil || len(entries) != 0 {
				t.Fatalf("parse = %v, %v; want the entry skipped", entries, err)
			}
		})
	}
}

func TestEVMOutboundConfigRejectsAPollIntervalThatCannotWork(t *testing.T) {
	for name, poll := range map[string]time.Duration{
		"zero": 0, "past a day": tasks.MaximumPollInterval + time.Microsecond,
	} {
		t.Run(name, func(t *testing.T) {
			config := validEVMOutboundConfig("[" + validEVMOutboundPolicyJSON(1) + "]")
			config.PollInterval = poll
			if _, _, _, err := config.resolve([]int64{1}); err == nil ||
				!strings.Contains(err.Error(), "EVM_OUTBOUND_POLL_INTERVAL") {
				t.Fatalf("poll interval %s: err = %v, want a refusal naming the setting", poll, err)
			}
		})
	}
}

func validEVMOutboundConfig(policies string) evmOutboundConfig {
	return evmOutboundConfig{Enabled: true, PoliciesJSON: policies, PollInterval: 30 * time.Second}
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
