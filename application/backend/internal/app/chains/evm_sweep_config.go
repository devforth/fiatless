package chains

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"fiatless/internal/evmsweep"
)

const (
	maximumEVMSweepLeaseDuration    = 5 * time.Minute
	maximumEVMSweepScheduleDuration = 24 * time.Hour
	maximumEVMSweepPageSize         = 1000
)

// evmSweepConfig is inert by default. Parsing it does not compose a task; that
// remains gated until execution, accounting, and recovery are complete.
type evmSweepConfig struct {
	Enabled              bool          `env:"EVM_SWEEP_ENABLED, default=false"`
	PoliciesJSON         string        `env:"EVM_SWEEP_POLICIES_JSON"`
	LeaseDuration        time.Duration `env:"EVM_SWEEP_LEASE_DURATION, default=2m"`
	PollInterval         time.Duration `env:"EVM_SWEEP_POLL_INTERVAL, default=30s"`
	PageSize             int           `env:"EVM_SWEEP_PAGE_SIZE, default=250"`
	ObservationMaxAge    time.Duration `env:"EVM_SWEEP_OBSERVATION_MAX_AGE, default=2m"`
	ReferenceMaxBlockGap int64         `env:"EVM_SWEEP_REFERENCE_MAX_BLOCK_GAP, default=12"`
	ProviderQuoteMaxAge  time.Duration `env:"EVM_SWEEP_PROVIDER_QUOTE_MAX_AGE, default=15s"`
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
	if config.LeaseDuration.Microseconds() <= 0 || config.LeaseDuration > maximumEVMSweepLeaseDuration {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"EVM sweep lease duration must be positive and no greater than %s",
			maximumEVMSweepLeaseDuration,
		)
	}
	if config.PollInterval.Microseconds() <= 0 || config.PollInterval > maximumEVMSweepScheduleDuration {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"EVM sweep poll interval must be positive and no greater than %s",
			maximumEVMSweepScheduleDuration,
		)
	}
	if config.PageSize <= 0 || config.PageSize > maximumEVMSweepPageSize {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"EVM sweep page size must be between 1 and %d", maximumEVMSweepPageSize,
		)
	}
	if err := config.validateFreshness(); err != nil {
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
		policies = append(policies, entry.assetPolicy(config))
	}
	set, err := evmsweep.NewPolicySet(policies)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	return set, true, nil
}

func (config evmSweepConfig) validateFreshness() error {
	if config.ObservationMaxAge < evmsweep.MinimumObservationMaxAge ||
		config.ObservationMaxAge > evmsweep.MaximumObservationMaxAge {
		return fmt.Errorf(
			"EVM sweep observation maximum age must be between %s and %s",
			evmsweep.MinimumObservationMaxAge, evmsweep.MaximumObservationMaxAge,
		)
	}
	if config.ReferenceMaxBlockGap < evmsweep.MinimumReferenceMaxBlockGap ||
		config.ReferenceMaxBlockGap > evmsweep.MaximumReferenceMaxBlockGap {
		return fmt.Errorf(
			"EVM sweep reference maximum block gap must be between %d and %d",
			evmsweep.MinimumReferenceMaxBlockGap, evmsweep.MaximumReferenceMaxBlockGap,
		)
	}
	if config.ProviderQuoteMaxAge < evmsweep.MinimumProviderQuoteMaxAge ||
		config.ProviderQuoteMaxAge > evmsweep.MaximumProviderQuoteMaxAge {
		return fmt.Errorf(
			"EVM sweep provider quote maximum age must be between %s and %s",
			evmsweep.MinimumProviderQuoteMaxAge, evmsweep.MaximumProviderQuoteMaxAge,
		)
	}
	if config.ProviderQuoteMaxAge > config.ObservationMaxAge {
		return errors.New(
			"EVM sweep provider quote maximum age must not exceed observation maximum age",
		)
	}
	return nil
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

func (entry evmSweepPolicyConfig) assetPolicy(config evmSweepConfig) evmsweep.AssetPolicy {
	policy := evmsweep.AssetPolicy{
		ChainID: entry.ChainID, AssetKey: entry.AssetKey,
		MinimumSweepAmount: entry.MinimumSweepAmount, RetainAmount: entry.RetainAmount,
		ObservationMaxAge:    config.ObservationMaxAge,
		ReferenceMaxBlockGap: config.ReferenceMaxBlockGap,
		ProviderQuoteMaxAge:  config.ProviderQuoteMaxAge,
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
