package chains

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/tasks"
)

// Constants, not knobs: both timeouts must fit inside the lease together.
const (
	evmOutboundLeaseDuration      = 2 * time.Minute
	evmOutboundObservationTimeout = 30 * time.Second
	evmOutboundBroadcastTimeout   = 30 * time.Second
	evmOutboundRetryDelay         = 15 * time.Second
)

type evmOutboundConfig struct {
	Enabled      bool          `env:"EVM_OUTBOUND_ENABLED, default=false"`
	PoliciesJSON string        `env:"EVM_OUTBOUND_POLICIES_JSON"`
	PollInterval time.Duration `env:"EVM_OUTBOUND_POLL_INTERVAL, default=30s"`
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

// Unreadable as a whole: deposits still compose; payouts, and the sweeps they price, stay off.
var errEVMOutboundPoliciesUnreadable = errors.New("EVM payouts and sweeping are off")

// refused names each runtime chain without a valid policy; a policy for no runtime chain is ignored.
func (config evmOutboundConfig) resolve(
	runtimeChainIDs []int64,
) (policies map[int64]evmoutbound.NetworkPolicy, enabled bool, refused map[int64]error, err error) {
	entries, err := parseEVMOutboundPolicies(config.PoliciesJSON)
	if err != nil {
		return nil, false, nil, fmt.Errorf("%w: %w; correct it and recreate the api with the new environment",
			errEVMOutboundPoliciesUnreadable, err)
	}
	if !config.Enabled {
		if len(entries) != 0 {
			return nil, false, nil, errors.New("EVM outbound policies require EVM_OUTBOUND_ENABLED=true")
		}
		return nil, false, nil, nil
	}
	if err := tasks.ValidatePollInterval("EVM_OUTBOUND_POLL_INTERVAL", config.PollInterval); err != nil {
		return nil, false, nil, err
	}
	if len(runtimeChainIDs) == 0 {
		return nil, false, nil, errors.New("enabled EVM outbound requires at least one runtime chain")
	}

	required := make(map[int64]struct{}, len(runtimeChainIDs))
	for _, chainID := range runtimeChainIDs {
		if chainID <= 0 {
			return nil, false, nil, errors.New("EVM outbound runtime chain IDs must be positive")
		}
		if _, duplicate := required[chainID]; duplicate {
			return nil, false, nil, fmt.Errorf("duplicate EVM outbound runtime chain ID %d", chainID)
		}
		required[chainID] = struct{}{}
	}

	policies = make(map[int64]evmoutbound.NetworkPolicy, len(entries))
	refused = make(map[int64]error)
	for _, entry := range entries {
		if _, ok := required[entry.ChainID]; !ok {
			applog.L().Warn("EVM outbound policy names no network this process runs; it is ignored",
				"chain_id", entry.ChainID)
			continue
		}
		if _, duplicate := policies[entry.ChainID]; duplicate {
			refused[entry.ChainID] = fmt.Errorf("duplicate EVM outbound policy for chain ID %d", entry.ChainID)
			continue
		}
		policy, err := entry.policy()
		if err != nil {
			refused[entry.ChainID] = fmt.Errorf("validate EVM outbound policy for chain ID %d: %w", entry.ChainID, err)
			continue
		}
		policies[entry.ChainID] = policy
	}
	for _, chainID := range runtimeChainIDs {
		if _, ok := policies[chainID]; !ok && refused[chainID] == nil {
			refused[chainID] = fmt.Errorf("missing EVM outbound policy for chain ID %d", chainID)
		}
	}
	for chainID := range refused {
		delete(policies, chainID)
	}
	return policies, true, refused, nil
}

// Each entry decodes on its own: an unreadable one is skipped, so only its network lacks a policy.
func parseEVMOutboundPolicies(raw string) ([]evmOutboundPolicyConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	var documents []json.RawMessage
	if err := decoder.Decode(&documents); err != nil {
		return nil, fmt.Errorf("decode EVM_OUTBOUND_POLICIES_JSON: %w", err)
	}
	if documents == nil {
		return nil, errors.New("EVM_OUTBOUND_POLICIES_JSON must be an array")
	}
	if err := requireEVMOutboundJSONEOF(decoder); err != nil {
		return nil, err
	}
	entries := make([]evmOutboundPolicyConfig, 0, len(documents))
	for index, document := range documents {
		entry, err := parseEVMOutboundPolicy(document)
		if err != nil {
			applog.L().Warn("EVM outbound policy skipped: it does not decode", "index", index, "error", err)
			continue
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func parseEVMOutboundPolicy(document json.RawMessage) (evmOutboundPolicyConfig, error) {
	var entry evmOutboundPolicyConfig
	if err := rejectDuplicateEVMOutboundJSONMembers(document); err != nil {
		return entry, err
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entry); err != nil {
		return entry, err
	}
	if entry.ChainID <= 0 {
		return entry, errors.New("no valid chain_id")
	}
	return entry, nil
}

func rejectDuplicateEVMOutboundJSONMembers(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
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
