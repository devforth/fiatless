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

func tronSweepPolicies(reference string) []evmsweep.AssetPolicy {
	return tronSweepPolicyChain.bindSweepPolicies(
		[]sweepPolicyRow{{AssetKey: "native", Minimum: "10", Retain: "0"}},
		map[uuid.UUID]sweepNetworkBinding{uuid.Nil: {Reference: reference}},
	)
}

func TestTronSweepIsOffByDefaultAndInert(t *testing.T) {
	_, enabled, err := resolveTronSweepPolicies(evmsweep.TronSweepTaskConfig{}, nil)
	if err != nil {
		t.Fatalf("the zero configuration failed to resolve: %v", err)
	}
	if enabled {
		t.Fatal("Tron sweeping is enabled by default")
	}
}

// Anti-vacuity for the refusals around it.
func TestValidTronSweepConfigurationResolves(t *testing.T) {
	set, enabled, err := resolveTronSweepPolicies(
		enabledTronSweepConfig(), tronSweepPolicies(tronSweepTestReference))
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

func TestTronSweepRefusesAPollIntervalThatCannotWork(t *testing.T) {
	for name, poll := range map[string]time.Duration{"zero": 0, "past a day": 25 * time.Hour} {
		config := enabledTronSweepConfig()
		config.PollInterval = poll
		_, enabled, err := resolveTronSweepPolicies(
			config, tronSweepPolicies(tronSweepTestReference))
		if err == nil || enabled || !strings.Contains(err.Error(), "TRON_SWEEP_POLL_INTERVAL") {
			t.Fatalf("a %s poll interval: enabled=%t err=%v", name, enabled, err)
		}
	}
}

func TestTronSweepRefusesAReferenceFromAnotherFamily(t *testing.T) {
	for _, reference := range []string{"", "1", "0x2B6653DC", "0x2b6653d"} {
		_, enabled, err := resolveTronSweepPolicies(
			enabledTronSweepConfig(), tronSweepPolicies(reference))
		if err == nil {
			t.Fatalf("reference %q was accepted (enabled=%t)", reference, enabled)
		}
		if !strings.Contains(err.Error(), "reference") ||
			!strings.Contains(err.Error(), `"tron"`) {
			t.Fatalf("reference %q was refused for an unrelated reason: %v",
				reference, err)
		}
	}
}
