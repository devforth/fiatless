package chains

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/evmsweep"
)

const (
	// evmSweepLeaseDuration must outlive one claim-sign-broadcast cycle; the
	// node budgets are derived from it (evmsweep.SweepTaskConfig).
	evmSweepLeaseDuration = 2 * time.Minute
	// evmSweepPageSize bounds how many deposit wallets one planning tick enrols.
	evmSweepPageSize = 250
)

// evmSweepConfig is inert by default: the switch, the policy and one cadence.
type evmSweepConfig struct {
	Enabled      bool          `env:"EVM_SWEEP_ENABLED, default=false"`
	PoliciesJSON string        `env:"EVM_SWEEP_POLICIES_JSON"`
	PollInterval time.Duration `env:"EVM_SWEEP_POLL_INTERVAL, default=30s"`
}

type evmSweepDurationOverride struct {
	value time.Duration
	set   bool
}

func (override *evmSweepDurationOverride) UnmarshalJSON(data []byte) error {
	if strings.TrimSpace(string(data)) == "null" {
		return errors.New("EVM sweep duration override must be a duration string")
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return errors.New("EVM sweep duration override must be a duration string")
	}
	value, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("parse EVM sweep duration override: %w", err)
	}
	override.value, override.set = value, true
	return nil
}

// resolve validates the EVM sweep configuration and returns the policy set
// plus whether sweeping is on. Each entry names its EIP-155 chain_id, so there
// is no runtime reference: it is derived from the chain id.
func (config evmSweepConfig) resolve() (evmsweep.PolicySet, bool, error) {
	return resolveSweepPolicies(
		evmSweepPolicyChain, config.Enabled, config.PollInterval, config.PoliciesJSON, "", nil,
	)
}
