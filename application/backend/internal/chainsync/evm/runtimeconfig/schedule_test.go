package runtimeconfig_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
)

// The defaults resolve, and each bound between two times is held to the nanosecond.
func TestResolveScheduleTakesTheDefaultsAndHoldsEachBound(t *testing.T) {
	defaults, err := runtimeconfig.ResolveSchedule(runtimeconfig.ScheduleConfig{})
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
	if err != nil || defaults != want {
		t.Fatalf("resolved defaults:\n got: %+v, %v\nwant: %+v", defaults, err, want)
	}

	lease := want.ScannerDrainTimeout + want.ScannerCleanupTimeout + want.ScannerLeaseSafetyMargin
	stale := want.ScannerDrainTimeout + want.ScannerPollInterval + want.WatchdogPollInterval
	for _, test := range []struct {
		field           string
		set             func(*runtimeconfig.ScheduleConfig, time.Duration)
		allowed, beyond time.Duration
		refusal         string
	}{
		{"lease", func(c *runtimeconfig.ScheduleConfig, d time.Duration) { c.ScannerLeaseDuration = d },
			lease + 1, lease, "must be shorter than scanner lease"},
		{"stale-after", func(c *runtimeconfig.ScheduleConfig, d time.Duration) { c.ScannerStaleAfter = d },
			stale, stale - 1, "must cover drain timeout"},
		{"drain", func(c *runtimeconfig.ScheduleConfig, d time.Duration) { c.ScannerDrainTimeout = d },
			want.ScannerPollInterval, want.ScannerPollInterval + 1, "must not exceed scanner poll"},
	} {
		config := want
		test.set(&config, test.allowed)
		if got, err := runtimeconfig.ResolveSchedule(config); err != nil || got != config {
			t.Errorf("%s %s = %+v, %v; want it kept as given", test.field, test.allowed, got, err)
		}
		test.set(&config, test.beyond)
		if _, err := runtimeconfig.ResolveSchedule(config); !errors.Is(err, runtimeconfig.ErrInvalidSchedule) ||
			!strings.Contains(err.Error(), test.refusal) {
			t.Errorf("%s %s = %v; want a refusal that it %s", test.field, test.beyond, err, test.refusal)
		}
	}
}
