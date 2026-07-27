package chains

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"time"

	"fiatless/internal/evmoutbound"
)

const (
	maximumEVMOutboundLeaseDuration    = 5 * time.Minute
	maximumEVMOutboundOperationTimeout = 2 * time.Minute
	maximumEVMOutboundScheduleDuration = 24 * time.Hour
)

// evmOutboundConfig is disabled by default. Enabling it requires an exact,
// deployment-owned policy for every EVM runtime network.
type evmOutboundConfig struct {
	Enabled                    bool          `env:"EVM_OUTBOUND_ENABLED, default=false"`
	PoliciesJSON               string        `env:"EVM_OUTBOUND_POLICIES_JSON"`
	LeaseDuration              time.Duration `env:"EVM_OUTBOUND_LEASE_DURATION, default=2m"`
	ObservationTimeout         time.Duration `env:"EVM_OUTBOUND_OBSERVATION_TIMEOUT, default=30s"`
	BroadcastTimeout           time.Duration `env:"EVM_OUTBOUND_BROADCAST_TIMEOUT, default=30s"`
	RetryDelay                 time.Duration `env:"EVM_OUTBOUND_RETRY_DELAY, default=15s"`
	BroadcastPollInterval      time.Duration `env:"EVM_OUTBOUND_BROADCAST_POLL_INTERVAL, default=10s"`
	SettlementPollInterval     time.Duration `env:"EVM_OUTBOUND_SETTLEMENT_POLL_INTERVAL, default=15s"`
	RecoveryPollInterval       time.Duration `env:"EVM_OUTBOUND_RECOVERY_POLL_INTERVAL, default=30s"`
	ReconciliationPollInterval time.Duration `env:"EVM_OUTBOUND_RECONCILIATION_POLL_INTERVAL, default=10s"`
}

type evmOutboundPolicyConfig struct {
	ChainID                int64  `json:"chain_id"`
	GasHeadroomBPS         uint64 `json:"gas_headroom_bps"`
	BaseFeeHeadroomBPS     uint64 `json:"base_fee_headroom_bps"`
	SlowFeeMultiplierBPS   uint64 `json:"slow_fee_multiplier_bps"`
	NormalFeeMultiplierBPS uint64 `json:"normal_fee_multiplier_bps"`
	FastFeeMultiplierBPS   uint64 `json:"fast_fee_multiplier_bps"`
	MaximumGasLimit        uint64 `json:"maximum_gas_limit"`
	MaximumFeePerGasAtomic string `json:"maximum_fee_per_gas_atomic"`
	MaximumTotalFeeAtomic  string `json:"maximum_total_fee_atomic"`
}

func (config evmOutboundConfig) resolve(
	runtimeChainIDs []int64,
) (map[int64]evmoutbound.NetworkPolicy, bool, error) {
	entries, err := parseEVMOutboundPolicies(config.PoliciesJSON)
	if err != nil {
		return nil, false, err
	}
	if !config.Enabled {
		if len(entries) != 0 {
			return nil, false, errors.New("EVM outbound policies require EVM_OUTBOUND_ENABLED=true")
		}
		return nil, false, nil
	}
	if err := config.validateDurations(); err != nil {
		return nil, false, err
	}
	if len(runtimeChainIDs) == 0 {
		return nil, false, errors.New("enabled EVM outbound requires at least one runtime chain")
	}

	required := make(map[int64]struct{}, len(runtimeChainIDs))
	for _, chainID := range runtimeChainIDs {
		if chainID <= 0 {
			return nil, false, errors.New("EVM outbound runtime chain IDs must be positive")
		}
		if _, duplicate := required[chainID]; duplicate {
			return nil, false, fmt.Errorf("duplicate EVM outbound runtime chain ID %d", chainID)
		}
		required[chainID] = struct{}{}
	}

	policies := make(map[int64]evmoutbound.NetworkPolicy, len(entries))
	for index, entry := range entries {
		if entry.ChainID <= 0 {
			return nil, false, fmt.Errorf("EVM outbound policy %d has an invalid chain ID", index)
		}
		if _, ok := required[entry.ChainID]; !ok {
			return nil, false, fmt.Errorf("EVM outbound policy has unexpected chain ID %d", entry.ChainID)
		}
		if _, duplicate := policies[entry.ChainID]; duplicate {
			return nil, false, fmt.Errorf("duplicate EVM outbound policy for chain ID %d", entry.ChainID)
		}
		policy, err := entry.policy()
		if err != nil {
			return nil, false, fmt.Errorf("validate EVM outbound policy for chain ID %d: %w", entry.ChainID, err)
		}
		policies[entry.ChainID] = policy
	}
	for _, chainID := range runtimeChainIDs {
		if _, ok := policies[chainID]; !ok {
			return nil, false, fmt.Errorf("missing EVM outbound policy for chain ID %d", chainID)
		}
	}
	return policies, true, nil
}

func (config evmOutboundConfig) validateDurations() error {
	values := []struct {
		name  string
		value time.Duration
		max   time.Duration
	}{
		{"lease duration", config.LeaseDuration, maximumEVMOutboundLeaseDuration},
		{"observation timeout", config.ObservationTimeout, maximumEVMOutboundOperationTimeout},
		{"broadcast timeout", config.BroadcastTimeout, maximumEVMOutboundOperationTimeout},
		{"retry delay", config.RetryDelay, maximumEVMOutboundScheduleDuration},
		{"broadcast poll interval", config.BroadcastPollInterval, maximumEVMOutboundScheduleDuration},
		{"settlement poll interval", config.SettlementPollInterval, maximumEVMOutboundScheduleDuration},
		{"recovery poll interval", config.RecoveryPollInterval, maximumEVMOutboundScheduleDuration},
		{"reconciliation poll interval", config.ReconciliationPollInterval, maximumEVMOutboundScheduleDuration},
	}
	for _, value := range values {
		if value.value.Microseconds() <= 0 || value.value > value.max {
			return fmt.Errorf("EVM outbound %s must be positive and no greater than %s", value.name, value.max)
		}
	}
	if config.ObservationTimeout >= config.LeaseDuration {
		return errors.New("EVM outbound observation timeout must be shorter than the lease")
	}
	if config.BroadcastTimeout >= config.LeaseDuration {
		return errors.New("EVM outbound broadcast timeout must be shorter than the lease")
	}
	if config.ObservationTimeout+config.BroadcastTimeout >= config.LeaseDuration {
		return errors.New("EVM outbound observation and broadcast timeouts must fit inside the lease")
	}
	return nil
}

func parseEVMOutboundPolicies(raw string) ([]evmOutboundPolicyConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	if err := rejectDuplicateEVMOutboundJSONMembers(raw); err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var entries []evmOutboundPolicyConfig
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode EVM_OUTBOUND_POLICIES_JSON: %w", err)
	}
	if entries == nil {
		return nil, errors.New("EVM_OUTBOUND_POLICIES_JSON must be an array")
	}
	if err := requireEVMOutboundJSONEOF(decoder); err != nil {
		return nil, err
	}
	return entries, nil
}

func rejectDuplicateEVMOutboundJSONMembers(raw string) error {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if err := scanUniqueEVMOutboundJSONValue(decoder); err != nil {
		return fmt.Errorf("decode EVM_OUTBOUND_POLICIES_JSON: %w", err)
	}
	return nil
}

func scanUniqueEVMOutboundJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delimiter {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return errors.New("EVM outbound JSON object member name must be a string")
			}
			if _, duplicate := seen[key]; duplicate {
				return errors.New("EVM_OUTBOUND_POLICIES_JSON has a duplicate object member")
			}
			seen[key] = struct{}{}
			if err := scanUniqueEVMOutboundJSONValue(decoder); err != nil {
				return err
			}
		}
	case '[':
		for decoder.More() {
			if err := scanUniqueEVMOutboundJSONValue(decoder); err != nil {
				return err
			}
		}
	default:
		return errors.New("invalid EVM outbound JSON delimiter")
	}
	_, err = decoder.Token()
	return err
}

func requireEVMOutboundJSONEOF(decoder *json.Decoder) error {
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("EVM_OUTBOUND_POLICIES_JSON has trailing data")
		}
		return fmt.Errorf("decode trailing EVM_OUTBOUND_POLICIES_JSON data: %w", err)
	}
	return nil
}

func (entry evmOutboundPolicyConfig) policy() (evmoutbound.NetworkPolicy, error) {
	maximumFeePerGas, err := parseEVMOutboundAtomic(entry.MaximumFeePerGasAtomic)
	if err != nil {
		return evmoutbound.NetworkPolicy{}, errors.New("invalid maximum fee per gas")
	}
	maximumTotalFee, err := parseEVMOutboundAtomic(entry.MaximumTotalFeeAtomic)
	if err != nil {
		return evmoutbound.NetworkPolicy{}, errors.New("invalid maximum total fee")
	}
	policy := evmoutbound.NetworkPolicy{
		GasHeadroomBPS: entry.GasHeadroomBPS, BaseFeeHeadroomBPS: entry.BaseFeeHeadroomBPS,
		SlowFeeMultiplierBPS:   entry.SlowFeeMultiplierBPS,
		NormalFeeMultiplierBPS: entry.NormalFeeMultiplierBPS,
		FastFeeMultiplierBPS:   entry.FastFeeMultiplierBPS,
		MaximumGasLimit:        entry.MaximumGasLimit,
		MaximumFeePerGasAtomic: maximumFeePerGas,
		MaximumTotalFeeAtomic:  maximumTotalFee,
	}
	if err := policy.Validate(); err != nil {
		return evmoutbound.NetworkPolicy{}, err
	}
	return policy, nil
}

func parseEVMOutboundAtomic(raw string) (*big.Int, error) {
	value, ok := new(big.Int).SetString(raw, 10)
	if !ok || value.String() != raw {
		return nil, errors.New("invalid canonical decimal integer")
	}
	return value, nil
}
