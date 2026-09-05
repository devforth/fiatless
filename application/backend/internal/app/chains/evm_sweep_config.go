package chains

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/tasks"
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

type evmSweepPolicyConfig struct {
	ChainID              int64                    `json:"chain_id"`
	AssetKey             string                   `json:"asset_key"`
	MinimumSweepAmount   string                   `json:"minimum_sweep_amount"`
	RetainAmount         string                   `json:"retain_amount"`
	ObservationMaxAge    evmSweepDurationOverride `json:"observation_max_age"`
	ReferenceMaxBlockGap *int64                   `json:"reference_max_block_gap"`
	ProviderQuoteMaxAge  evmSweepDurationOverride `json:"provider_quote_max_age"`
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

func (config evmSweepConfig) resolve() (evmsweep.PolicySet, bool, error) {
	entries, err := parseEVMSweepPolicies(config.PoliciesJSON)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if !config.Enabled {
		if len(entries) != 0 {
			return evmsweep.PolicySet{}, false, errors.New(
				"EVM sweep policies require EVM_SWEEP_ENABLED=true",
			)
		}
		set, err := evmsweep.NewPolicySet(nil)
		return set, false, err
	}
	if err := tasks.ValidatePollInterval("EVM_SWEEP_POLL_INTERVAL", config.PollInterval); err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if len(entries) == 0 {
		return evmsweep.PolicySet{}, false, errors.New("enabled EVM sweep requires at least one asset policy")
	}
	policies := make([]evmsweep.AssetPolicy, 0, len(entries))
	for _, entry := range entries {
		if err := entry.validateExplicitFreshness(); err != nil {
			return evmsweep.PolicySet{}, false, err
		}
		policies = append(policies, entry.assetPolicy())
	}
	// NewPolicySet validates every policy, overrides included, against the
	// freshness bounds in evmsweep.
	set, err := evmsweep.NewPolicySet(policies)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	return set, true, nil
}

func (entry evmSweepPolicyConfig) validateExplicitFreshness() error {
	if entry.ObservationMaxAge.set && entry.ObservationMaxAge.value == 0 {
		return errors.New("EVM sweep observation maximum age override must not be zero")
	}
	if entry.ReferenceMaxBlockGap != nil && *entry.ReferenceMaxBlockGap == 0 {
		return errors.New("EVM sweep reference maximum block gap override must not be zero")
	}
	if entry.ProviderQuoteMaxAge.set && entry.ProviderQuoteMaxAge.value == 0 {
		return errors.New("EVM sweep provider quote maximum age override must not be zero")
	}
	return nil
}

func (entry evmSweepPolicyConfig) assetPolicy() evmsweep.AssetPolicy {
	policy := evmsweep.AssetPolicy{
		ChainID: entry.ChainID, AssetKey: entry.AssetKey,
		MinimumSweepAmount: entry.MinimumSweepAmount, RetainAmount: entry.RetainAmount,
		ObservationMaxAge:    evmsweep.DefaultObservationMaxAge,
		ReferenceMaxBlockGap: evmsweep.DefaultReferenceMaxBlockGap,
		ProviderQuoteMaxAge:  evmsweep.DefaultProviderQuoteMaxAge,
	}
	if entry.ObservationMaxAge.set {
		policy.ObservationMaxAge = entry.ObservationMaxAge.value
	}
	if entry.ReferenceMaxBlockGap != nil {
		policy.ReferenceMaxBlockGap = *entry.ReferenceMaxBlockGap
	}
	if entry.ProviderQuoteMaxAge.set {
		policy.ProviderQuoteMaxAge = entry.ProviderQuoteMaxAge.value
	}
	return policy
}

func parseEVMSweepPolicies(raw string) ([]evmSweepPolicyConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	if err := rejectDuplicateEVMOutboundJSONMembers(raw); err != nil {
		return nil, errors.New(strings.ReplaceAll(err.Error(), "EVM_OUTBOUND", "EVM_SWEEP"))
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var entries []evmSweepPolicyConfig
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode EVM_SWEEP_POLICIES_JSON: %w", err)
	}
	if entries == nil {
		return nil, errors.New("EVM_SWEEP_POLICIES_JSON must be an array")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("EVM_SWEEP_POLICIES_JSON has trailing data")
		}
		return nil, fmt.Errorf("decode trailing EVM_SWEEP_POLICIES_JSON data: %w", err)
	}
	return entries, nil
}
