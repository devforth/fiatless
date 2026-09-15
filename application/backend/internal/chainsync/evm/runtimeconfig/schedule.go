package runtimeconfig

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// These defaults bound one scheduler invocation rather than overall catch-up;
// nothing sets a ScheduleConfig field from the environment.
const (
	DefaultScannerPollInterval      = 10 * time.Second
	DefaultScannerDrainTimeout      = 8 * time.Second
	DefaultScannerLeaseDuration     = 15 * time.Second
	DefaultScannerCleanupTimeout    = 2 * time.Second
	DefaultScannerLeaseSafetyMargin = 2 * time.Second
	DefaultScannerStaleAfter        = 30 * time.Second

	DefaultWatchdogPollInterval = 5 * time.Second
	DefaultWatchdogTimeout      = 2 * time.Second

	DefaultConfirmationPollInterval = 5 * time.Second
	DefaultConfirmationTimeout      = 4 * time.Second

	DefaultLiveDrainMaxSteps                = 32
	DefaultLivePrefetchDepth                = 8
	MaximumLivePrefetchDepth                = 64
	MaximumLiveDrainSteps                   = 1024
	DefaultConfirmationDrainMaxTransactions = 128
	MaximumConfirmationDrainTransactions    = 4096
)

var ErrInvalidSchedule = errors.New("invalid EVM runtime schedule")

// ScheduleConfig is the timing and work-budget contract shared by one EVM
// network's scanner, watchdog and confirmation projector. A zero field takes
// the default; a negative one is refused.
type ScheduleConfig struct {
	ScannerPollInterval      time.Duration
	ScannerDrainTimeout      time.Duration
	ScannerLeaseDuration     time.Duration
	ScannerCleanupTimeout    time.Duration
	ScannerLeaseSafetyMargin time.Duration
	ScannerStaleAfter        time.Duration

	WatchdogPollInterval time.Duration
	WatchdogTimeout      time.Duration

	ConfirmationPollInterval time.Duration
	ConfirmationTimeout      time.Duration

	LiveDrainMaxSteps                int
	ConfirmationDrainMaxTransactions int
	// LivePrefetchDepth is how many blocks the scanner keeps in flight ahead of
	// the one it is committing; zero disables the prefetch.
	LivePrefetchDepth int
}

// ResolveSchedule applies defaults to zero fields, then validates the
// scheduler, lease, health and drain relationships.
func ResolveSchedule(config ScheduleConfig) (ScheduleConfig, error) {
	applyScheduleDefaults(&config)

	for _, field := range []struct {
		name  string
		value time.Duration
	}{
		{name: "scanner poll interval", value: config.ScannerPollInterval},
		{name: "scanner drain timeout", value: config.ScannerDrainTimeout},
		{name: "scanner lease duration", value: config.ScannerLeaseDuration},
		{name: "scanner cleanup timeout", value: config.ScannerCleanupTimeout},
		{name: "scanner lease safety margin", value: config.ScannerLeaseSafetyMargin},
		{name: "scanner stale-after interval", value: config.ScannerStaleAfter},
		{name: "watchdog poll interval", value: config.WatchdogPollInterval},
		{name: "watchdog timeout", value: config.WatchdogTimeout},
		{name: "confirmation poll interval", value: config.ConfirmationPollInterval},
		{name: "confirmation timeout", value: config.ConfirmationTimeout},
	} {
		if field.value <= 0 {
			return ScheduleConfig{}, fmt.Errorf("%w: %s must be positive", ErrInvalidSchedule, field.name)
		}
	}

	if config.LivePrefetchDepth < 0 || config.LivePrefetchDepth > MaximumLivePrefetchDepth {
		return ScheduleConfig{}, fmt.Errorf(
			"%w: live prefetch depth must be between 0 and %d",
			ErrInvalidSchedule, MaximumLivePrefetchDepth,
		)
	}
	if config.LiveDrainMaxSteps <= 0 || config.LiveDrainMaxSteps > MaximumLiveDrainSteps {
		return ScheduleConfig{}, fmt.Errorf(
			"%w: live drain max steps must be between 1 and %d",
			ErrInvalidSchedule, MaximumLiveDrainSteps,
		)
	}
	if config.ConfirmationDrainMaxTransactions <= 0 ||
		config.ConfirmationDrainMaxTransactions > MaximumConfirmationDrainTransactions {
		return ScheduleConfig{}, fmt.Errorf(
			"%w: confirmation drain max transactions must be between 1 and %d",
			ErrInvalidSchedule, MaximumConfirmationDrainTransactions,
		)
	}

	if config.ScannerDrainTimeout > config.ScannerPollInterval {
		return ScheduleConfig{}, fmt.Errorf(
			"%w: scanner drain timeout must not exceed scanner poll interval",
			ErrInvalidSchedule,
		)
	}
	if config.WatchdogTimeout >= config.WatchdogPollInterval {
		return ScheduleConfig{}, fmt.Errorf(
			"%w: watchdog timeout must be shorter than watchdog poll interval",
			ErrInvalidSchedule,
		)
	}
	if config.ConfirmationTimeout > config.ConfirmationPollInterval {
		return ScheduleConfig{}, fmt.Errorf(
			"%w: confirmation timeout must not exceed confirmation poll interval",
			ErrInvalidSchedule,
		)
	}

	minimumLease, ok := addDurations(
		config.ScannerDrainTimeout,
		config.ScannerCleanupTimeout,
		config.ScannerLeaseSafetyMargin,
	)
	if !ok {
		return ScheduleConfig{}, fmt.Errorf("%w: scanner lease safety calculation overflows", ErrInvalidSchedule)
	}
	if minimumLease >= config.ScannerLeaseDuration {
		return ScheduleConfig{}, fmt.Errorf(
			"%w: scanner drain timeout plus cleanup timeout and safety margin must be shorter than scanner lease",
			ErrInvalidSchedule,
		)
	}

	minimumStaleAfter, ok := addDurations(
		config.ScannerDrainTimeout,
		config.ScannerPollInterval,
		config.WatchdogPollInterval,
	)
	if !ok {
		return ScheduleConfig{}, fmt.Errorf("%w: scanner stale-after safety calculation overflows", ErrInvalidSchedule)
	}
	if config.ScannerStaleAfter < minimumStaleAfter {
		return ScheduleConfig{}, fmt.Errorf(
			"%w: scanner stale-after interval must cover drain timeout plus scanner and watchdog poll intervals",
			ErrInvalidSchedule,
		)
	}

	return config, nil
}

func applyScheduleDefaults(config *ScheduleConfig) {
	if config.ScannerPollInterval == 0 {
		config.ScannerPollInterval = DefaultScannerPollInterval
	}
	if config.ScannerDrainTimeout == 0 {
		config.ScannerDrainTimeout = DefaultScannerDrainTimeout
	}
	if config.ScannerLeaseDuration == 0 {
		config.ScannerLeaseDuration = DefaultScannerLeaseDuration
	}
	if config.ScannerCleanupTimeout == 0 {
		config.ScannerCleanupTimeout = DefaultScannerCleanupTimeout
	}
	if config.ScannerLeaseSafetyMargin == 0 {
		config.ScannerLeaseSafetyMargin = DefaultScannerLeaseSafetyMargin
	}
	if config.ScannerStaleAfter == 0 {
		config.ScannerStaleAfter = DefaultScannerStaleAfter
	}
	if config.WatchdogPollInterval == 0 {
		config.WatchdogPollInterval = DefaultWatchdogPollInterval
	}
	if config.WatchdogTimeout == 0 {
		config.WatchdogTimeout = DefaultWatchdogTimeout
	}
	if config.ConfirmationPollInterval == 0 {
		config.ConfirmationPollInterval = DefaultConfirmationPollInterval
	}
	if config.ConfirmationTimeout == 0 {
		config.ConfirmationTimeout = DefaultConfirmationTimeout
	}
	if config.LiveDrainMaxSteps == 0 {
		config.LiveDrainMaxSteps = DefaultLiveDrainMaxSteps
	}
	if config.LivePrefetchDepth == 0 {
		config.LivePrefetchDepth = DefaultLivePrefetchDepth
	}
	if config.ConfirmationDrainMaxTransactions == 0 {
		config.ConfirmationDrainMaxTransactions = DefaultConfirmationDrainMaxTransactions
	}
}

func addDurations(values ...time.Duration) (time.Duration, bool) {
	var total time.Duration
	for _, value := range values {
		// ResolveSchedule establishes positivity before calling this helper.
		if value <= 0 || total > time.Duration(math.MaxInt64)-value {
			return 0, false
		}
		total += value
	}
	return total, true
}
