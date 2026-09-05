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

const validTronSweepPolicies = `[{"asset_key":"trx","minimum_sweep_amount":"10","retain_amount":"0"}]`

// TestTronSweepIsOffByDefaultAndInert proves the default configuration composes
// nothing at all.
//
// Default-off is the whole safety posture for a money path: an operator who has
// not deliberately turned sweeping on must get a deployment that cannot move a
// customer's deposit, and must get it without having to configure anything.
func TestTronSweepIsOffByDefaultAndInert(t *testing.T) {
	_, enabled, err := resolveTronSweepPolicies(
		evmsweep.TronSweepTaskConfig{}, "", tronSweepTestReference,
	)
	if err != nil {
		t.Fatalf("the zero configuration failed to resolve: %v", err)
	}
	if enabled {
		t.Fatal("Tron sweeping is enabled by default")
	}
}

// TestTronSweepPoliciesWithoutTheSwitchAreRefused covers the configuration
// mistake that would otherwise be silent.
//
// An operator who wrote TRON_SWEEP_POLICIES_JSON believes sweeping is on. If the
// policies were quietly ignored, deposits would accumulate on deposit addresses
// indefinitely and nothing would say why.
func TestTronSweepPoliciesWithoutTheSwitchAreRefused(t *testing.T) {
	_, enabled, err := resolveTronSweepPolicies(
		evmsweep.TronSweepTaskConfig{}, validTronSweepPolicies, tronSweepTestReference,
	)
	if err == nil {
		t.Fatal("policies were accepted with the switch off")
	}
	if enabled {
		t.Fatal("a refused configuration reported sweeping as enabled")
	}
	if !strings.Contains(err.Error(), "TRON_SWEEP_ENABLED=true") {
		t.Fatalf("the error does not name the switch: %v", err)
	}
}

// TestEnabledTronSweepRequiresAPolicy proves the reverse mistake is caught too.
//
// A lane with no policy claims no asset, so ClaimPlanningForNetworks matches
// nothing and the worker runs forever without doing anything. That is
// indistinguishable from a healthy idle lane, which is why it must fail at
// startup instead.
func TestEnabledTronSweepRequiresAPolicy(t *testing.T) {
	_, enabled, err := resolveTronSweepPolicies(
		enabledTronSweepConfig(), "", tronSweepTestReference,
	)
	if err == nil || enabled {
		t.Fatalf("an enabled sweep with no policy resolved: enabled=%t err=%v", enabled, err)
	}
	if !strings.Contains(err.Error(), "at least one asset policy") {
		t.Fatalf("the error does not name the missing policy: %v", err)
	}
}

// TestValidTronSweepConfigurationResolves is the positive case, and it exists so
// the refusals above cannot all be passing for the wrong reason.
func TestValidTronSweepConfigurationResolves(t *testing.T) {
	_, enabled, err := resolveTronSweepPolicies(
		enabledTronSweepConfig(), validTronSweepPolicies, tronSweepTestReference,
	)
	if err != nil {
		t.Fatalf("a valid Tron sweep configuration was refused: %v", err)
	}
	if !enabled {
		t.Fatal("a valid enabled configuration reported sweeping as off")
	}
}

// TestTronSweepPolicyParsingIsStrict proves a typo is a startup failure rather
// than a silent default.
//
// The dangerous case is the third: a misspelled retain_amount decodes to the
// zero value, which is a VALID policy meaning "retain nothing". The address
// would be swept to zero and every row involved would look correct.
func TestTronSweepPolicyParsingIsStrict(t *testing.T) {
	for name, policies := range map[string]string{
		"an unknown field": `[{"asset_key":"trx","minimum_sweep_amount":"10",` +
			`"retain_amount":"0","retian_amount":"5"}]`,
		"a duplicate member": `[{"asset_key":"trx","asset_key":"usdt",` +
			`"minimum_sweep_amount":"10","retain_amount":"0"}]`,
		"trailing data": validTronSweepPolicies + `{"asset_key":"x"}`,
		"an object instead of an array": `{"asset_key":"trx",` +
			`"minimum_sweep_amount":"10","retain_amount":"0"}`,
		"a non-canonical amount": `[{"asset_key":"trx",` +
			`"minimum_sweep_amount":"10.","retain_amount":"0"}]`,
		"an uppercase asset key": `[{"asset_key":"TRX",` +
			`"minimum_sweep_amount":"10","retain_amount":"0"}]`,
		"a zero minimum": `[{"asset_key":"trx",` +
			`"minimum_sweep_amount":"0","retain_amount":"0"}]`,
		"a zero freshness override": `[{"asset_key":"trx",` +
			`"minimum_sweep_amount":"10","retain_amount":"0",` +
			`"observation_max_age":"0s"}]`,
	} {
		if _, enabled, err := resolveTronSweepPolicies(
			enabledTronSweepConfig(), policies, tronSweepTestReference,
		); err == nil {
			t.Fatalf("%s was accepted (enabled=%t)", name, enabled)
		}
	}
}

// TestTronSweepRefusesAPollIntervalThatCannotWork: zero is a tight loop and a
// day is a lane that looks dead, and the refusal has to name the setting.
func TestTronSweepRefusesAPollIntervalThatCannotWork(t *testing.T) {
	for name, poll := range map[string]time.Duration{"zero": 0, "past a day": 25 * time.Hour} {
		config := enabledTronSweepConfig()
		config.PollInterval = poll
		_, enabled, err := resolveTronSweepPolicies(
			config, validTronSweepPolicies, tronSweepTestReference,
		)
		if err == nil || enabled || !strings.Contains(err.Error(), "TRON_SWEEP_POLL_INTERVAL") {
			t.Fatalf("a %s poll interval: enabled=%t err=%v", name, enabled, err)
		}
	}
}

// TestTronSweepRefusesAReferenceFromAnotherFamily proves the reference the chain
// supplies is validated rather than trusted.
//
// The reference is what binds every policy to a network. An EIP-155 one reaching
// here would build a policy no Tron session can ever match, and a lane that
// matches no policy does not fail — it idles.
func TestTronSweepRefusesAReferenceFromAnotherFamily(t *testing.T) {
	for _, reference := range []string{"", "1", "0x2B6653DC", "0x2b6653d"} {
		_, enabled, err := resolveTronSweepPolicies(
			enabledTronSweepConfig(), validTronSweepPolicies, reference,
		)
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
