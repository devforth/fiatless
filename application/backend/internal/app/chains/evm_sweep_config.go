package chains

import (
	"time"

	"fiatless/internal/evmsweep"
)

const (
	// Must outlive one claim-sign-broadcast cycle; the node budgets derive from it.
	evmSweepLeaseDuration = 2 * time.Minute
	evmSweepPageSize      = 250
)

type evmSweepConfig struct {
	Enabled      bool          `env:"EVM_SWEEP_ENABLED, default=false"`
	PollInterval time.Duration `env:"EVM_SWEEP_POLL_INTERVAL, default=30s"`
}

func (config evmSweepConfig) resolve(
	policies []evmsweep.AssetPolicy,
) (evmsweep.PolicySet, bool, error) {
	return resolveSweepPolicies(
		evmSweepPolicyChain, config.Enabled, config.PollInterval, policies, nil,
	)
}
