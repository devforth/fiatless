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

// tronSweepProviderID labels every observation, quote and broadcast this lane
// records. It is distinct from the withdrawal lane's "tron-grpc" so an audit
// can tell which lane produced a row even though both talk to the same node
// through the same client.
const tronSweepProviderID = "tron-sweep-grpc"

// tronSweepPolicyConfig is the per-asset policy entry for TRON_SWEEP_POLICIES_JSON.
//
// It deliberately has no namespace or reference field. Both are supplied by the
// chain from its own process mode, because they are facts about the deployment
// rather than choices: an operator who typed the Nile reference into a mainnet
// deployment would produce a policy that silently matches nothing, and a sweep
// lane that matches no policy does not fail -- it just never claims a session.
type tronSweepPolicyConfig struct {
	AssetKey             string                   `json:"asset_key"`
	MinimumSweepAmount   string                   `json:"minimum_sweep_amount"`
	RetainAmount         string                   `json:"retain_amount"`
	ObservationMaxAge    evmSweepDurationOverride `json:"observation_max_age"`
	ReferenceMaxBlockGap *int64                   `json:"reference_max_block_gap"`
	ProviderQuoteMaxAge  evmSweepDurationOverride `json:"provider_quote_max_age"`
}

// resolveTronSweepPolicies validates the Tron sweep configuration and returns the
// policy set, plus whether sweeping is actually on.
//
// The freshness defaults are the evmsweep constants: they bound how stale a
// balance observation and a fee quote may be when a plan commits, which is
// about how long this deployment's own pipeline takes, not about the chain.
// NewPolicySet validates every policy, overrides included, against the bounds.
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
		// A policy present with the switch off is a configuration mistake worth
		// naming: the operator believes sweeping is configured and it is not.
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
			// Namespace and Reference identify the network; ChainID stays zero,
			// which is what the schema's chain-identity pairing requires off
			// EIP-155. Setting it to anything would make the policy unmatchable
			// and the lane silently idle.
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

// parseTronSweepPolicies decodes strictly: unknown fields, duplicate members and
// trailing data are all refused.
//
// Strictness is what makes a typo a startup failure instead of a silent default.
// A misspelled "retain_amount" that decoded to the zero value would sweep an
// address to nothing, and nothing about the resulting plan would look wrong.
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
