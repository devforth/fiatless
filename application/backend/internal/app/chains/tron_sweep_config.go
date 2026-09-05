package chains

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"fiatless/internal/evmsweep"
	"fiatless/internal/tasks"
)

// tronSweepProviderID labels this lane's rows; distinct from the withdrawal
// lane's "tron-grpc" so an audit can tell which lane wrote one.
const tronSweepProviderID = "tron-sweep-grpc"

// tronSweepPolicyConfig is the per-asset entry of TRON_SWEEP_POLICIES_JSON. It
// has no namespace or reference: both follow from the process mode, and a
// mistyped reference would produce a policy that matches nothing, and a lane
// matching no policy never claims a session.
type tronSweepPolicyConfig struct {
	AssetKey             string                   `json:"asset_key"`
	MinimumSweepAmount   string                   `json:"minimum_sweep_amount"`
	RetainAmount         string                   `json:"retain_amount"`
	ObservationMaxAge    evmSweepDurationOverride `json:"observation_max_age"`
	ReferenceMaxBlockGap *int64                   `json:"reference_max_block_gap"`
	ProviderQuoteMaxAge  evmSweepDurationOverride `json:"provider_quote_max_age"`
}

// resolveTronSweepPolicies validates the Tron sweep configuration and returns
// the policy set plus whether sweeping is on. NewPolicySet validates every
// policy, overrides included, against the evmsweep freshness bounds.
func resolveTronSweepPolicies(
	config evmsweep.TronSweepTaskConfig,
	policiesJSON string,
	reference string,
) (evmsweep.PolicySet, bool, error) {
	entries, err := parseTronSweepPolicies(policiesJSON)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if !config.Enabled {
		// A policy present with the switch off is a configuration mistake worth naming.
		if len(entries) != 0 {
			return evmsweep.PolicySet{}, false, errors.New(
				"Tron sweep policies require TRON_SWEEP_ENABLED=true",
			)
		}
		set, err := evmsweep.NewPolicySet(nil)
		return set, false, err
	}
	if err := tasks.ValidatePollInterval("TRON_SWEEP_POLL_INTERVAL", config.PollInterval); err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if len(entries) == 0 {
		return evmsweep.PolicySet{}, false, errors.New(
			"enabled Tron sweep requires at least one asset policy",
		)
	}

	policies := make([]evmsweep.AssetPolicy, 0, len(entries))
	for _, entry := range entries {
		if err := entry.validateExplicitFreshness(); err != nil {
			return evmsweep.PolicySet{}, false, err
		}
		policy := evmsweep.AssetPolicy{
			// ChainID stays zero off EIP-155, as the schema's chain-identity pairing
			// requires; anything else makes the policy unmatchable and the lane idle.
			Namespace:            "tron",
			Reference:            reference,
			AssetKey:             entry.AssetKey,
			MinimumSweepAmount:   entry.MinimumSweepAmount,
			RetainAmount:         entry.RetainAmount,
			ObservationMaxAge:    evmsweep.DefaultObservationMaxAge,
			ReferenceMaxBlockGap: evmsweep.TronReferenceMaxBlockGap,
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
		policies = append(policies, policy)
	}
	set, err := evmsweep.NewPolicySet(policies)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	return set, true, nil
}

func (entry tronSweepPolicyConfig) validateExplicitFreshness() error {
	if entry.ObservationMaxAge.set && entry.ObservationMaxAge.value == 0 {
		return errors.New("Tron sweep observation maximum age override must not be zero")
	}
	if entry.ReferenceMaxBlockGap != nil && *entry.ReferenceMaxBlockGap == 0 {
		return errors.New("Tron sweep reference maximum block gap override must not be zero")
	}
	if entry.ProviderQuoteMaxAge.set && entry.ProviderQuoteMaxAge.value == 0 {
		return errors.New("Tron sweep provider quote maximum age override must not be zero")
	}
	return nil
}

// parseTronSweepPolicies decodes strictly: unknown fields, duplicate members
// and trailing data are refused, so a misspelled "retain_amount" is a startup
// failure rather than a zero that sweeps an address to nothing.
func parseTronSweepPolicies(raw string) ([]tronSweepPolicyConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	if err := rejectDuplicateEVMOutboundJSONMembers(raw); err != nil {
		return nil, errors.New(strings.ReplaceAll(err.Error(), "EVM_OUTBOUND", "TRON_SWEEP"))
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var entries []tronSweepPolicyConfig
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode TRON_SWEEP_POLICIES_JSON: %w", err)
	}
	if entries == nil {
		return nil, errors.New("TRON_SWEEP_POLICIES_JSON must be an array")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("TRON_SWEEP_POLICIES_JSON has trailing data")
		}
		return nil, fmt.Errorf("decode trailing TRON_SWEEP_POLICIES_JSON data: %w", err)
	}
	return entries, nil
}
