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
	maximumTronSweepLeaseDuration    = 5 * time.Minute
	maximumTronSweepScheduleDuration = 24 * time.Hour
	maximumTronSweepPageSize         = 1000

	// tronSweepProviderID labels every observation, quote and broadcast this
	// lane records. It is distinct from the withdrawal lane's "tron-grpc" so an
	// audit can tell which lane produced a row even though both talk to the same
	// node through the same client.
	tronSweepProviderID = "tron-sweep-grpc"
)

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
// The freshness defaults come from the EVM sweep constants rather than a second
// set of Tron constants. That is not laziness about Tron's block time: these
// bound how stale a balance observation and a fee quote may be when a plan
// commits, and that window is about how long this deployment's own pipeline takes,
// not about the chain.
func resolveTronSweepPolicies(
	config evmsweep.TronSweepTaskConfig,
	policiesJSON string,
	reference string,
) (evmsweep.PolicySet, bool, error) {
	observationMaxAge := config.ObservationMaxAge
	referenceMaxBlockGap := config.ReferenceMaxBlockGap
	providerQuoteMaxAge := config.ProviderQuoteMaxAge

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
	if config.LeaseDuration.Microseconds() <= 0 ||
		config.LeaseDuration > maximumTronSweepLeaseDuration {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"Tron sweep lease duration must be positive and no greater than %s",
			maximumTronSweepLeaseDuration,
		)
	}
	if config.PlanningPageSize <= 0 || config.PlanningPageSize > maximumTronSweepPageSize {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"Tron sweep planning page size must be between 1 and %d",
			maximumTronSweepPageSize,
		)
	}
	if config.NodeTimeout.Microseconds() <= 0 ||
		config.BroadcastTimeout.Microseconds() <= 0 {
		return evmsweep.PolicySet{}, false, errors.New(
			"Tron sweep node and broadcast timeouts must both be positive",
		)
	}
	// Both node calls happen inside the lease, and the lease must still have room
	// to commit afterwards. A configuration that fails this would sign against a
	// lease that expired mid-call, which the database refuses -- after the
	// signature exists.
	if config.NodeTimeout >= config.LeaseDuration ||
		config.BroadcastTimeout >= config.LeaseDuration {
		return evmsweep.PolicySet{}, false, errors.New(
			"Tron sweep node and broadcast timeouts must each be shorter than the lease",
		)
	}
	// THE BROADCAST HOLDS THE SESSION ROW WHILE IT TALKS TO THE NODE.
	//
	// BroadcastInitial runs its send callback INSIDE the database transaction, and
	// that transaction opened with lockReservationSessionForItem -- FOR UPDATE OF
	// session. That is deliberate in the shared lane: recording the send
	// atomically with the attempt state is what stops bytes reaching the wire
	// with no durable record, which is the ambiguity this whole lane exists to
	// remove. It is not something to undo here.
	//
	// The consequence is a coupling that only shows under load. One session
	// covers every deposit wallet of a project/asset pair, and ReserveNext takes
	// the SAME session row FOR UPDATE for a different item. So a reservation
	// waits out any in-flight broadcast. If the broadcast may hold that row for
	// longer than the reservation's own deadline, reservations fail on a lane
	// that is otherwise healthy -- and they fail as node timeouts, pointing at
	// the node rather than at the lock.
	//
	// Requiring the broadcast budget to fit inside the reservation budget makes
	// the wait survivable. It does not make the two concurrent.
	//
	// ponytail: the real fix is narrowing that session lock to FOR SHARE --
	// neither path modifies the session, both take it only to serialise against
	// cancellation -- but that is shared EVM money-path locking and wants review,
	// not a drive-by change.
	if config.BroadcastTimeout >= config.NodeTimeout {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"Tron sweep broadcast timeout (%s) must be shorter than the node timeout "+
				"(%s): a broadcast holds the sweep session row while it sends, and a "+
				"concurrent reservation waits on that row within its own node budget",
			config.BroadcastTimeout, config.NodeTimeout,
		)
	}
	if err := validateTronSweepIntervals(config); err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if err := validateTronSweepFreshness(
		observationMaxAge, referenceMaxBlockGap, providerQuoteMaxAge,
	); err != nil {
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
			ObservationMaxAge:    observationMaxAge,
			ReferenceMaxBlockGap: referenceMaxBlockGap,
			ProviderQuoteMaxAge:  providerQuoteMaxAge,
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

func validateTronSweepIntervals(config evmsweep.TronSweepTaskConfig) error {
	for _, interval := range []struct {
		name  string
		value time.Duration
	}{
		{"TRON_SWEEP_SESSION_POLL_INTERVAL", config.SessionPollInterval},
		{"TRON_SWEEP_PLANNING_POLL_INTERVAL", config.PlanningPollInterval},
		{"TRON_SWEEP_RESERVE_POLL_INTERVAL", config.ReservePollInterval},
		{"TRON_SWEEP_BROADCAST_POLL_INTERVAL", config.BroadcastPollInterval},
		{"TRON_SWEEP_SETTLEMENT_POLL_INTERVAL", config.SettlementPollInterval},
		{"TRON_SWEEP_RECOVERY_POLL_INTERVAL", config.RecoveryPollInterval},
		{"TRON_SWEEP_EXPIRY_POLL_INTERVAL", config.ExpiryPollInterval},
	} {
		if interval.value.Microseconds() <= 0 ||
			interval.value > maximumTronSweepScheduleDuration {
			return fmt.Errorf(
				"%s must be positive and no greater than %s",
				interval.name, maximumTronSweepScheduleDuration,
			)
		}
	}
	return nil
}

func validateTronSweepFreshness(
	observationMaxAge time.Duration,
	referenceMaxBlockGap int64,
	providerQuoteMaxAge time.Duration,
) error {
	if observationMaxAge < evmsweep.MinimumObservationMaxAge ||
		observationMaxAge > evmsweep.MaximumObservationMaxAge {
		return fmt.Errorf(
			"Tron sweep observation maximum age must be between %s and %s",
			evmsweep.MinimumObservationMaxAge, evmsweep.MaximumObservationMaxAge,
		)
	}
	if referenceMaxBlockGap < evmsweep.MinimumReferenceMaxBlockGap ||
		referenceMaxBlockGap > evmsweep.MaximumReferenceMaxBlockGap {
		return fmt.Errorf(
			"Tron sweep reference maximum block gap must be between %d and %d",
			evmsweep.MinimumReferenceMaxBlockGap, evmsweep.MaximumReferenceMaxBlockGap,
		)
	}
	if providerQuoteMaxAge < evmsweep.MinimumProviderQuoteMaxAge ||
		providerQuoteMaxAge > evmsweep.MaximumProviderQuoteMaxAge {
		return fmt.Errorf(
			"Tron sweep provider quote maximum age must be between %s and %s",
			evmsweep.MinimumProviderQuoteMaxAge, evmsweep.MaximumProviderQuoteMaxAge,
		)
	}
	// A quote may not outlive the observation it was taken against. If it could,
	// a plan would pin a fee ceiling derived from a block the observation itself
	// already considers too old to trust.
	if providerQuoteMaxAge > observationMaxAge {
		return errors.New(
			"Tron sweep provider quote maximum age must not exceed observation maximum age",
		)
	}
	return nil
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
