package chains

import (
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
)

const tronSweepTestReference = "0x2b6653dc"

func enabledTronSweepConfig() evmsweep.TronSweepTaskConfig {
	return evmsweep.TronSweepTaskConfig{Enabled: true, PollInterval: 30 * time.Second}
}

// A lane switched off reads nothing and refuses nothing.
func TestTronSweepSwitchedOffIsInert(t *testing.T) {
	enabled, err := resolveTronSweepPolicies(evmsweep.TronSweepTaskConfig{})
	if err != nil || enabled {
		t.Fatalf("the zero configuration: enabled=%t err=%v", enabled, err)
	}
}

// Anti-vacuity for the refusals around it.
func TestValidTronSweepConfigurationResolves(t *testing.T) {
	enabled, err := resolveTronSweepPolicies(enabledTronSweepConfig())
	if err != nil || !enabled {
		t.Fatalf("a valid enabled configuration: enabled=%t err=%v", enabled, err)
	}
}

func TestTronSweepRefusesAPollIntervalThatCannotWork(t *testing.T) {
	for name, poll := range map[string]time.Duration{"zero": 0, "past a day": 25 * time.Hour} {
		config := enabledTronSweepConfig()
		config.PollInterval = poll
		enabled, err := resolveTronSweepPolicies(config)
		if err == nil || enabled || !strings.Contains(err.Error(), "TRON_SWEEP_POLL_INTERVAL") {
			t.Fatalf("a %s poll interval: enabled=%t err=%v", name, enabled, err)
		}
	}
}
