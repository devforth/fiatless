package runtimeconfig_test

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
)

func resolvedDefaultSchedule(t *testing.T) runtimeconfig.ScheduleConfig {
	t.Helper()
	config, err := runtimeconfig.ResolveSchedule(runtimeconfig.ScheduleConfig{})
	if err != nil {
		t.Fatalf("resolve default schedule: %v", err)
	}
	return config
}

func TestResolveScheduleAppliesSafeDefaults(t *testing.T) {
	got := resolvedDefaultSchedule(t)
	want := runtimeconfig.ScheduleConfig{
		ScannerPollInterval:              runtimeconfig.DefaultScannerPollInterval,
		ScannerDrainTimeout:              runtimeconfig.DefaultScannerDrainTimeout,
		ScannerLeaseDuration:             runtimeconfig.DefaultScannerLeaseDuration,
		ScannerCleanupTimeout:            runtimeconfig.DefaultScannerCleanupTimeout,
		ScannerLeaseSafetyMargin:         runtimeconfig.DefaultScannerLeaseSafetyMargin,
		ScannerStaleAfter:                runtimeconfig.DefaultScannerStaleAfter,
		WatchdogPollInterval:             runtimeconfig.DefaultWatchdogPollInterval,
		WatchdogTimeout:                  runtimeconfig.DefaultWatchdogTimeout,
		ConfirmationPollInterval:         runtimeconfig.DefaultConfirmationPollInterval,
		ConfirmationTimeout:              runtimeconfig.DefaultConfirmationTimeout,
		LiveDrainMaxSteps:                runtimeconfig.DefaultLiveDrainMaxSteps,
		ConfirmationDrainMaxTransactions: runtimeconfig.DefaultConfirmationDrainMaxTransactions,
		LivePrefetchDepth:                runtimeconfig.DefaultLivePrefetchDepth,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolved defaults:\n got: %+v\nwant: %+v", got, want)
	}

	minimumLease := got.ScannerDrainTimeout + got.ScannerCleanupTimeout + got.ScannerLeaseSafetyMargin
	if minimumLease >= got.ScannerLeaseDuration {
		t.Fatalf("unsafe default lease: required=%s lease=%s", minimumLease, got.ScannerLeaseDuration)
	}
	minimumStaleAfter := got.ScannerDrainTimeout + got.ScannerPollInterval + got.WatchdogPollInterval
	if got.ScannerStaleAfter < minimumStaleAfter {
		t.Fatalf("unsafe default stale interval: required=%s stale-after=%s", minimumStaleAfter, got.ScannerStaleAfter)
	}
}

func TestResolveSchedulePreservesExplicitValues(t *testing.T) {
	config := resolvedDefaultSchedule(t)
	config.LiveDrainMaxSteps = 1
	config.ConfirmationDrainMaxTransactions = 1

	resolved, err := runtimeconfig.ResolveSchedule(config)
	if err != nil {
		t.Fatalf("resolve explicit schedule: %v", err)
	}
	if !reflect.DeepEqual(resolved, config) {
		t.Fatalf("explicit schedule changed: got=%+v want=%+v", resolved, config)
	}
}

func TestResolveScheduleRejectsEveryNegativeField(t *testing.T) {
	tests := []struct {
		name     string
		contains string
		mutate   func(*runtimeconfig.ScheduleConfig)
	}{
		{name: "scanner poll", contains: "scanner poll", mutate: func(c *runtimeconfig.ScheduleConfig) { c.ScannerPollInterval = -1 }},
		{name: "scanner drain", contains: "scanner drain", mutate: func(c *runtimeconfig.ScheduleConfig) { c.ScannerDrainTimeout = -1 }},
		{name: "scanner lease", contains: "scanner lease duration", mutate: func(c *runtimeconfig.ScheduleConfig) { c.ScannerLeaseDuration = -1 }},
		{name: "scanner cleanup", contains: "scanner cleanup", mutate: func(c *runtimeconfig.ScheduleConfig) { c.ScannerCleanupTimeout = -1 }},
		{name: "scanner margin", contains: "scanner lease safety", mutate: func(c *runtimeconfig.ScheduleConfig) { c.ScannerLeaseSafetyMargin = -1 }},
		{name: "scanner stale", contains: "scanner stale-after", mutate: func(c *runtimeconfig.ScheduleConfig) { c.ScannerStaleAfter = -1 }},
		{name: "watchdog poll", contains: "watchdog poll", mutate: func(c *runtimeconfig.ScheduleConfig) { c.WatchdogPollInterval = -1 }},
		{name: "watchdog timeout", contains: "watchdog timeout", mutate: func(c *runtimeconfig.ScheduleConfig) { c.WatchdogTimeout = -1 }},
		{name: "confirmation poll", contains: "confirmation poll", mutate: func(c *runtimeconfig.ScheduleConfig) { c.ConfirmationPollInterval = -1 }},
		{name: "confirmation timeout", contains: "confirmation timeout", mutate: func(c *runtimeconfig.ScheduleConfig) { c.ConfirmationTimeout = -1 }},
		{name: "live bound", contains: "live drain max steps", mutate: func(c *runtimeconfig.ScheduleConfig) { c.LiveDrainMaxSteps = -1 }},
		{name: "confirmation bound", contains: "confirmation drain max transactions", mutate: func(c *runtimeconfig.ScheduleConfig) { c.ConfirmationDrainMaxTransactions = -1 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := resolvedDefaultSchedule(t)
			test.mutate(&config)
			_, err := runtimeconfig.ResolveSchedule(config)
			if !errors.Is(err, runtimeconfig.ErrInvalidSchedule) || !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("error = %v, want invalid schedule containing %q", err, test.contains)
			}
		})
	}
}

func TestResolveScheduleEnforcesFiniteWorkCaps(t *testing.T) {
	t.Run("exact caps accepted", func(t *testing.T) {
		config := resolvedDefaultSchedule(t)
		config.LiveDrainMaxSteps = runtimeconfig.MaximumLiveDrainSteps
		config.ConfirmationDrainMaxTransactions = runtimeconfig.MaximumConfirmationDrainTransactions
		if _, err := runtimeconfig.ResolveSchedule(config); err != nil {
			t.Fatalf("resolve exact caps: %v", err)
		}
	})

	for _, test := range []struct {
		name     string
		contains string
		mutate   func(*runtimeconfig.ScheduleConfig)
	}{
		{
			name: "live above cap", contains: "live drain max steps",
			mutate: func(c *runtimeconfig.ScheduleConfig) { c.LiveDrainMaxSteps = runtimeconfig.MaximumLiveDrainSteps + 1 },
		},
		{
			name: "confirmation above cap", contains: "confirmation drain max transactions",
			mutate: func(c *runtimeconfig.ScheduleConfig) {
				c.ConfirmationDrainMaxTransactions = runtimeconfig.MaximumConfirmationDrainTransactions + 1
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := resolvedDefaultSchedule(t)
			test.mutate(&config)
			_, err := runtimeconfig.ResolveSchedule(config)
			if !errors.Is(err, runtimeconfig.ErrInvalidSchedule) || !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("error = %v, want invalid schedule containing %q", err, test.contains)
			}
		})
	}
}

func TestResolveScheduleEnforcesTimeoutPollBoundaries(t *testing.T) {
	t.Run("scanner equality accepted", func(t *testing.T) {
		config := resolvedDefaultSchedule(t)
		config.ScannerDrainTimeout = config.ScannerPollInterval
		if _, err := runtimeconfig.ResolveSchedule(config); err != nil {
			t.Fatalf("resolve equal scanner timeout and poll: %v", err)
		}

		config.ScannerDrainTimeout++
		_, err := runtimeconfig.ResolveSchedule(config)
		if !errors.Is(err, runtimeconfig.ErrInvalidSchedule) || !strings.Contains(err.Error(), "must not exceed scanner poll") {
			t.Fatalf("scanner timeout boundary error = %v", err)
		}
	})

	t.Run("watchdog requires strict margin", func(t *testing.T) {
		config := resolvedDefaultSchedule(t)
		config.WatchdogTimeout = config.WatchdogPollInterval - time.Nanosecond
		if _, err := runtimeconfig.ResolveSchedule(config); err != nil {
			t.Fatalf("resolve watchdog timeout below poll: %v", err)
		}

		config.WatchdogTimeout = config.WatchdogPollInterval
		_, err := runtimeconfig.ResolveSchedule(config)
		if !errors.Is(err, runtimeconfig.ErrInvalidSchedule) || !strings.Contains(err.Error(), "shorter than watchdog poll") {
			t.Fatalf("watchdog timeout boundary error = %v", err)
		}
	})

	t.Run("confirmation equality accepted", func(t *testing.T) {
		config := resolvedDefaultSchedule(t)
		config.ConfirmationTimeout = config.ConfirmationPollInterval
		if _, err := runtimeconfig.ResolveSchedule(config); err != nil {
			t.Fatalf("resolve equal confirmation timeout and poll: %v", err)
		}

		config.ConfirmationTimeout++
		_, err := runtimeconfig.ResolveSchedule(config)
		if !errors.Is(err, runtimeconfig.ErrInvalidSchedule) || !strings.Contains(err.Error(), "must not exceed confirmation poll") {
			t.Fatalf("confirmation timeout boundary error = %v", err)
		}
	})
}

func TestResolveScheduleEnforcesLeaseBoundary(t *testing.T) {
	config := resolvedDefaultSchedule(t)
	required := config.ScannerDrainTimeout + config.ScannerCleanupTimeout + config.ScannerLeaseSafetyMargin
	config.ScannerLeaseDuration = required + time.Nanosecond
	if _, err := runtimeconfig.ResolveSchedule(config); err != nil {
		t.Fatalf("resolve lease with strict margin: %v", err)
	}

	config.ScannerLeaseDuration = required
	_, err := runtimeconfig.ResolveSchedule(config)
	if !errors.Is(err, runtimeconfig.ErrInvalidSchedule) || !strings.Contains(err.Error(), "must be shorter than scanner lease") {
		t.Fatalf("lease equality boundary error = %v", err)
	}
}

func TestResolveScheduleEnforcesStaleAfterBoundary(t *testing.T) {
	config := resolvedDefaultSchedule(t)
	required := config.ScannerDrainTimeout + config.ScannerPollInterval + config.WatchdogPollInterval
	config.ScannerStaleAfter = required
	if _, err := runtimeconfig.ResolveSchedule(config); err != nil {
		t.Fatalf("resolve exact stale-after minimum: %v", err)
	}

	config.ScannerStaleAfter = required - time.Nanosecond
	_, err := runtimeconfig.ResolveSchedule(config)
	if !errors.Is(err, runtimeconfig.ErrInvalidSchedule) || !strings.Contains(err.Error(), "must cover drain timeout") {
		t.Fatalf("stale-after boundary error = %v", err)
	}
}

func TestResolveScheduleFailsClosedOnDurationSumOverflow(t *testing.T) {
	t.Run("lease calculation", func(t *testing.T) {
		config := resolvedDefaultSchedule(t)
		config.ScannerPollInterval = time.Duration(math.MaxInt64)
		config.ScannerDrainTimeout = time.Duration(math.MaxInt64)
		config.ScannerCleanupTimeout = 1
		config.ScannerLeaseSafetyMargin = 1
		config.ScannerLeaseDuration = time.Duration(math.MaxInt64)
		config.ScannerStaleAfter = time.Duration(math.MaxInt64)

		_, err := runtimeconfig.ResolveSchedule(config)
		if !errors.Is(err, runtimeconfig.ErrInvalidSchedule) || !strings.Contains(err.Error(), "lease safety calculation overflows") {
			t.Fatalf("lease overflow error = %v", err)
		}
	})

	t.Run("stale-after calculation", func(t *testing.T) {
		config := resolvedDefaultSchedule(t)
		large := time.Duration(math.MaxInt64 / 2)
		config.ScannerPollInterval = large
		config.ScannerDrainTimeout = large
		config.ScannerCleanupTimeout = 1
		config.ScannerLeaseSafetyMargin = 1
		config.ScannerLeaseDuration = large + 3
		config.ScannerStaleAfter = time.Duration(math.MaxInt64)
		config.WatchdogPollInterval = large
		config.WatchdogTimeout = 1

		_, err := runtimeconfig.ResolveSchedule(config)
		if !errors.Is(err, runtimeconfig.ErrInvalidSchedule) || !strings.Contains(err.Error(), "stale-after safety calculation overflows") {
			t.Fatalf("stale-after overflow error = %v", err)
		}
	})
}
