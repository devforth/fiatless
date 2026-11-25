package chains

import (
	"testing"

	"fiatless/internal/evmsweep"
)

const tronSweepTestReference = "0x2b6653dc"

func enabledTronSweepConfig() evmsweep.TronSweepTaskConfig {
	return evmsweep.TronSweepTaskConfig{Enabled: true}
}

// A lane switched off reads nothing and refuses nothing.
func TestTronSweepSwitchedOffIsInert(t *testing.T) {
	t.Parallel()
	enabled, err := resolveTronSweepPolicies(evmsweep.TronSweepTaskConfig{})
	if err != nil || enabled {
		t.Fatalf("the zero configuration: enabled=%t err=%v", enabled, err)
	}
}

// Anti-vacuity for the refusals around it.
func TestValidTronSweepConfigurationResolves(t *testing.T) {
	t.Parallel()
	enabled, err := resolveTronSweepPolicies(enabledTronSweepConfig())
	if err != nil || !enabled {
		t.Fatalf("a valid enabled configuration: enabled=%t err=%v", enabled, err)
	}
}
