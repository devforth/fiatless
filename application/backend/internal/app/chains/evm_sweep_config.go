package chains

import "time"

const (
	// Must outlive one claim-sign-broadcast cycle; the node budgets derive from it.
	evmSweepLeaseDuration = 2 * time.Minute
	evmSweepPageSize      = 250
	evmSweepPollInterval  = 30 * time.Second
)

type evmSweepConfig struct {
	// On when unset: config.ReadSettings.
	Enabled bool `env:"EVM_SWEEP_ENABLED, default=false"`
	// Tests only: zero polls every evmSweepPollInterval.
	PollInterval time.Duration
}

func (config evmSweepConfig) resolve() (bool, error) {
	return resolveSweepPolicies(config.Enabled, nil)
}
