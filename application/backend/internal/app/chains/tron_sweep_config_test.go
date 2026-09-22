package chains

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/evmsweep"
)

const tronSweepTestReference = "0x2b6653dc"

func enabledTronSweepConfig() evmsweep.TronSweepTaskConfig {
	return evmsweep.TronSweepTaskConfig{Enabled: true, PollInterval: 30 * time.Second}
}

// tronSweepPolicies binds one TRX policy to reference the way the loader binds
// a row from chain_sweep_policies.
func tronSweepPolicies(reference string) []evmsweep.AssetPolicy {
	return tronSweepPolicyChain.bindSweepPolicies(
		[]sweepPolicyRow{{AssetKey: "native", Minimum: "10", Retain: "0"}},
		map[uuid.UUID]sweepNetworkBinding{uuid.Nil: {Reference: reference}},
	)
}

// TestTronSweepIsOffByDefaultAndInert proves the default configuration composes
// nothing at all.
//
// Default-off is the whole safety posture for a money path: an operator who has
// not deliberately turned sweeping on must get a deployment that cannot move a
// customer's deposit, and must get it without having to configure anything.
func TestTronSweepIsOffByDefaultAndInert(t *testing.T) {
	_, enabled, err := resolveTronSweepPolicies(evmsweep.TronSweepTaskConfig{}, "", nil)
	if err != nil {
		t.Fatalf("the zero configuration failed to resolve: %v", err)
	}
	if enabled {
		t.Fatal("Tron sweeping is enabled by default")
	}
}

// The refusal must name the Tron variable, not another family's.
func TestTheRetiredTronPolicyVariableIsRefusedByName(t *testing.T) {
	_, enabled, err := resolveTronSweepPolicies(
		enabledTronSweepConfig(), `[{"asset_key":"native"}]`, tronSweepPolicies(tronSweepTestReference))
	if err == nil || enabled {
		t.Fatalf("TRON_SWEEP_POLICIES_JSON was accepted: enabled=%t err=%v", enabled, err)
	}
	if !strings.Contains(err.Error(), "TRON_SWEEP_POLICIES_JSON") {
		t.Fatalf("the refusal does not name the variable to unset: %v", err)
	}
}

// TestValidTronSweepConfigurationResolves is the positive case, and it exists so
// the refusals around it cannot all be passing for the wrong reason.
func TestValidTronSweepConfigurationResolves(t *testing.T) {
	set, enabled, err := resolveTronSweepPolicies(
		enabledTronSweepConfig(), "", tronSweepPolicies(tronSweepTestReference))
	if err != nil {
		t.Fatalf("a valid Tron sweep configuration was refused: %v", err)
	}
	if !enabled {
		t.Fatal("a valid enabled configuration reported sweeping as off")
	}
	if keys := set.AssetKeys(evmsweep.TronProfile.Namespace, tronSweepTestReference); len(keys) != 1 {
		t.Fatalf("the Tron network resolved %v, want its one policy", keys)
	}
}

// TestTronSweepRefusesAPollIntervalThatCannotWork: zero is a tight loop and a
// day is a lane that looks dead, and the refusal has to name the setting.
func TestTronSweepRefusesAPollIntervalThatCannotWork(t *testing.T) {
	for name, poll := range map[string]time.Duration{"zero": 0, "past a day": 25 * time.Hour} {
		config := enabledTronSweepConfig()
		config.PollInterval = poll
		_, enabled, err := resolveTronSweepPolicies(
			config, "", tronSweepPolicies(tronSweepTestReference))
		if err == nil || enabled || !strings.Contains(err.Error(), "TRON_SWEEP_POLL_INTERVAL") {
			t.Fatalf("a %s poll interval: enabled=%t err=%v", name, enabled, err)
		}
	}
}

// TestTronSweepRefusesAReferenceFromAnotherFamily: a wrong reference would bind
// policies no Tron session can match, and the lane would idle.
func TestTronSweepRefusesAReferenceFromAnotherFamily(t *testing.T) {
	for _, reference := range []string{"", "1", "0x2B6653DC", "0x2b6653d"} {
		_, enabled, err := resolveTronSweepPolicies(
			enabledTronSweepConfig(), "", tronSweepPolicies(reference))
		if err == nil {
			t.Fatalf("reference %q was accepted (enabled=%t)", reference, enabled)
		}
		// The refusal must be ABOUT the reference. Without this, a later change
		// that refused every configuration for some unrelated reason would leave
		// this test green while proving nothing -- which is how a negative test
		// becomes decoration.
		if !strings.Contains(err.Error(), "reference") ||
			!strings.Contains(err.Error(), `"tron"`) {
			t.Fatalf("reference %q was refused for an unrelated reason: %v",
				reference, err)
		}
	}
}
