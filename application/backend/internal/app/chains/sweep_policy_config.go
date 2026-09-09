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

// sweepPolicyChain is what differs between the four chains' sweep policy
// resolution: the label every refusal carries, the settings it names, and how
// a policy is bound to its network.
type sweepPolicyChain struct {
	// label prefixes every refusal: "Tron sweep policies require ...".
	label string
	// env is the shared prefix of the chain's sweep settings: <env>_ENABLED,
	// <env>_POLICIES_JSON and <env>_POLL_INTERVAL.
	env string
	// namespace is the CAIP-2 namespace a policy binds to through the runtime
	// reference. Empty on EIP-155, where each entry names its chain_id instead.
	namespace string
	// referenceMaxBlockGap is the chain's own default for the freshness bound.
	referenceMaxBlockGap int64
}

var (
	evmSweepPolicyChain = sweepPolicyChain{
		label: "EVM", env: "EVM_SWEEP",
		referenceMaxBlockGap: evmsweep.DefaultReferenceMaxBlockGap,
	}
	tronSweepPolicyChain = sweepPolicyChain{
		label: "Tron", env: "TRON_SWEEP", namespace: evmsweep.TronProfile.Namespace,
		referenceMaxBlockGap: evmsweep.TronReferenceMaxBlockGap,
	}
	solanaSweepPolicyChain = sweepPolicyChain{
		label: "Solana", env: "SOLANA_SWEEP", namespace: evmsweep.SolanaProfile.Namespace,
		referenceMaxBlockGap: evmsweep.SolanaReferenceMaxBlockGap,
	}
	xrplSweepPolicyChain = sweepPolicyChain{
		label: "XRPL", env: "XRPL_SWEEP", namespace: evmsweep.XRPLProfile.Namespace,
		referenceMaxBlockGap: evmsweep.XRPLReferenceMaxBlockGap,
	}
)

// sweepPolicyConfig is the per-asset entry of <env>_POLICIES_JSON. There is no
// namespace or reference member: both follow from the process mode, and a
// mistyped reference would produce a policy that matches nothing, and a lane
// matching no policy never claims a session. chain_id is admissible only on
// EIP-155; a pointer so that the member's presence off it, even as zero, is
// refused rather than ignored.
type sweepPolicyConfig struct {
	ChainID              *int64                   `json:"chain_id"`
	AssetKey             string                   `json:"asset_key"`
	MinimumSweepAmount   string                   `json:"minimum_sweep_amount"`
	RetainAmount         string                   `json:"retain_amount"`
	ObservationMaxAge    evmSweepDurationOverride `json:"observation_max_age"`
	ReferenceMaxBlockGap *int64                   `json:"reference_max_block_gap"`
	ProviderQuoteMaxAge  evmSweepDurationOverride `json:"provider_quote_max_age"`
}

// resolveSweepPolicies validates one chain's sweep configuration and returns
// the policy set plus whether sweeping is on. feeCheck validates the chain's
// own fee setting once the switch is on and before the cadence, so the failure
// names the setting; nil when the chain has none. NewPolicySet validates every
// policy, overrides included, against the evmsweep freshness bounds.
func resolveSweepPolicies(
	chain sweepPolicyChain,
	enabled bool,
	pollInterval time.Duration,
	policiesJSON string,
	reference string,
	feeCheck func() error,
) (evmsweep.PolicySet, bool, error) {
	entries, err := chain.parsePolicies(policiesJSON)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if !enabled {
		// A policy present with the switch off is a configuration mistake worth naming.
		if len(entries) != 0 {
			return evmsweep.PolicySet{}, false, fmt.Errorf(
				"%s sweep policies require %s_ENABLED=true", chain.label, chain.env,
			)
		}
		set, err := evmsweep.NewPolicySet(nil)
		return set, false, err
	}
	if feeCheck != nil {
		if err := feeCheck(); err != nil {
			return evmsweep.PolicySet{}, false, err
		}
	}
	if err := tasks.ValidatePollInterval(chain.env+"_POLL_INTERVAL", pollInterval); err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if len(entries) == 0 {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"enabled %s sweep requires at least one asset policy", chain.label,
		)
	}

	policies := make([]evmsweep.AssetPolicy, 0, len(entries))
	for _, entry := range entries {
		if err := chain.validateExplicitFreshness(entry); err != nil {
			return evmsweep.PolicySet{}, false, err
		}
		policies = append(policies, chain.assetPolicy(entry, reference))
	}
	set, err := evmsweep.NewPolicySet(policies)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	return set, true, nil
}

// validateExplicitFreshness refuses an explicit zero override here, because
// NewPolicySet would normalise it to the default and the operator's "0s" would
// silently mean two minutes.
func (chain sweepPolicyChain) validateExplicitFreshness(entry sweepPolicyConfig) error {
	if entry.ObservationMaxAge.set && entry.ObservationMaxAge.value == 0 {
		return fmt.Errorf("%s sweep observation maximum age override must not be zero", chain.label)
	}
	if entry.ReferenceMaxBlockGap != nil && *entry.ReferenceMaxBlockGap == 0 {
		return fmt.Errorf("%s sweep reference maximum block gap override must not be zero", chain.label)
	}
	if entry.ProviderQuoteMaxAge.set && entry.ProviderQuoteMaxAge.value == 0 {
		return fmt.Errorf("%s sweep provider quote maximum age override must not be zero", chain.label)
	}
	return nil
}

// assetPolicy binds one entry to the chain: by chain_id on EIP-155, by the
// runtime reference elsewhere, where ChainID stays zero as the schema's
// chain-identity pairing requires (anything else makes the policy unmatchable
// and the lane idle). Explicit overrides replace the chain's defaults.
func (chain sweepPolicyChain) assetPolicy(
	entry sweepPolicyConfig, reference string,
) evmsweep.AssetPolicy {
	policy := evmsweep.AssetPolicy{
		Namespace:            chain.namespace,
		Reference:            reference,
		AssetKey:             entry.AssetKey,
		MinimumSweepAmount:   entry.MinimumSweepAmount,
		RetainAmount:         entry.RetainAmount,
		ObservationMaxAge:    evmsweep.DefaultObservationMaxAge,
		ReferenceMaxBlockGap: chain.referenceMaxBlockGap,
		ProviderQuoteMaxAge:  evmsweep.DefaultProviderQuoteMaxAge,
	}
	if entry.ChainID != nil {
		policy.ChainID = *entry.ChainID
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

// parsePolicies decodes strictly: unknown fields, duplicate members and
// trailing data are refused, so a misspelled "retain_amount" is a startup
// failure rather than a zero that sweeps an address to nothing.
func (chain sweepPolicyChain) parsePolicies(raw string) ([]sweepPolicyConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	variable := chain.env + "_POLICIES_JSON"
	if err := rejectDuplicateEVMOutboundJSONMembers(raw); err != nil {
		return nil, errors.New(strings.ReplaceAll(err.Error(), "EVM_OUTBOUND", chain.env))
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var entries []sweepPolicyConfig
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode %s: %w", variable, err)
	}
	if entries == nil {
		return nil, fmt.Errorf("%s must be an array", variable)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("%s has trailing data", variable)
		}
		return nil, fmt.Errorf("decode trailing %s data: %w", variable, err)
	}
	if chain.namespace != "" {
		for _, entry := range entries {
			if entry.ChainID != nil {
				return nil, fmt.Errorf(
					"%s entries carry no chain_id: the network follows from the process mode",
					variable,
				)
			}
		}
	}
	return entries, nil
}
