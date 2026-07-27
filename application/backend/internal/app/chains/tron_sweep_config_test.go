package chains

import (
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
)

const tronSweepTestReference = "0x2b6653dc"

func enabledTronSweepConfig() evmsweep.TronSweepTaskConfig {
	return evmsweep.TronSweepTaskConfig{
		Enabled: true, Owner: "fiatless-tron-sweep",
		LeaseDuration: 2 * time.Minute, PlanningPageSize: 250,
		NodeTimeout: 20 * time.Second, BroadcastTimeout: 15 * time.Second,
		ObservationMaxAge: 2 * time.Minute, ReferenceMaxBlockGap: 20,
		ProviderQuoteMaxAge:    15 * time.Second,
		SessionPollInterval:    5 * time.Minute,
		PlanningPollInterval:   30 * time.Second,
		ReservePollInterval:    10 * time.Second,
		BroadcastPollInterval:  5 * time.Second,
		SettlementPollInterval: 15 * time.Second,
		RecoveryPollInterval:   30 * time.Second,
		ExpiryPollInterval:     time.Minute,
	}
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

// TestTronSweepRefusesTimeoutsAndIntervalsThatCannotWork covers the bounds whose
// violation only shows up under load.
func TestTronSweepRefusesTimeoutsAndIntervalsThatCannotWork(t *testing.T) {
	tests := map[string]func(*evmsweep.TronSweepTaskConfig){
		// Both node calls happen inside the lease. A timeout at or beyond the
		// lease lets a slow node consume the whole window, and the signature then
		// lands against a lease that has already expired.
		"node timeout at the lease": func(c *evmsweep.TronSweepTaskConfig) {
			c.NodeTimeout = c.LeaseDuration
		},
		"broadcast timeout past the lease": func(c *evmsweep.TronSweepTaskConfig) {
			c.BroadcastTimeout = c.LeaseDuration + time.Second
		},
		// A broadcast holds the sweep session row FOR UPDATE while it sends, and
		// a concurrent reservation for another item of the SAME session waits on
		// that row inside its own node budget. A broadcast allowed to outlast
		// that budget starves reservations on an otherwise healthy lane, and
		// they fail as node timeouts pointing at the node rather than the lock.
		"broadcast timeout at the node timeout": func(c *evmsweep.TronSweepTaskConfig) {
			c.BroadcastTimeout = c.NodeTimeout
		},
		"broadcast timeout past the node timeout": func(c *evmsweep.TronSweepTaskConfig) {
			c.BroadcastTimeout = c.NodeTimeout + time.Second
		},
		"lease past the execution ceiling": func(c *evmsweep.TronSweepTaskConfig) {
			c.LeaseDuration = time.Hour
		},
		"page size past the planning ceiling": func(c *evmsweep.TronSweepTaskConfig) {
			c.PlanningPageSize = maximumTronSweepPageSize + 1
		},
		// A quote that may outlive its observation would pin a fee ceiling
		// derived from a block the observation itself considers too stale.
		"quote older than the observation": func(c *evmsweep.TronSweepTaskConfig) {
			c.ProviderQuoteMaxAge = c.ObservationMaxAge + time.Second
		},
		"observation age below the floor": func(c *evmsweep.TronSweepTaskConfig) {
			c.ObservationMaxAge = time.Millisecond
			c.ProviderQuoteMaxAge = time.Millisecond
		},
		"block gap past the ceiling": func(c *evmsweep.TronSweepTaskConfig) {
			c.ReferenceMaxBlockGap = evmsweep.MaximumReferenceMaxBlockGap + 1
		},
		"a zero poll interval": func(c *evmsweep.TronSweepTaskConfig) {
			c.ExpiryPollInterval = 0
		},
		"a poll interval past a day": func(c *evmsweep.TronSweepTaskConfig) {
			c.SessionPollInterval = 25 * time.Hour
		},
	}
	for name, mutate := range tests {
		config := enabledTronSweepConfig()
		mutate(&config)
		if _, enabled, err := resolveTronSweepPolicies(
			config, validTronSweepPolicies, tronSweepTestReference,
		); err == nil {
			t.Fatalf("%s was accepted (enabled=%t)", name, enabled)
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
