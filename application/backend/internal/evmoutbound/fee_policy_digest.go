package evmoutbound

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"fiatless/internal/models"
)

// NetworkPolicyDigest identifies the complete, validated pricing policy used
// to produce durable EVM fee evidence.
func NetworkPolicyDigest(policy NetworkPolicy, feePolicy models.WithdrawalFeePolicy) (string, error) {
	if err := policy.Validate(); err != nil {
		return "", err
	}
	if !feePolicy.Valid() {
		return "", errors.New("invalid durable EVM fee policy")
	}

	canonical, err := json.Marshal(struct {
		SchemaVersion          string `json:"schema_version"`
		FeeClass               string `json:"fee_class"`
		GasHeadroomBPS         uint64 `json:"gas_headroom_bps"`
		BaseFeeHeadroomBPS     uint64 `json:"base_fee_headroom_bps"`
		SlowFeeMultiplierBPS   uint64 `json:"slow_fee_multiplier_bps"`
		NormalFeeMultiplierBPS uint64 `json:"normal_fee_multiplier_bps"`
		FastFeeMultiplierBPS   uint64 `json:"fast_fee_multiplier_bps"`
		MaximumGasLimit        uint64 `json:"maximum_gas_limit"`
		MaximumFeePerGasAtomic string `json:"maximum_fee_per_gas_atomic"`
		MaximumTotalFeeAtomic  string `json:"maximum_total_fee_atomic"`
	}{
		SchemaVersion:          "evm-outbound-fee-policy/v1",
		FeeClass:               string(feePolicy),
		GasHeadroomBPS:         policy.GasHeadroomBPS,
		BaseFeeHeadroomBPS:     policy.BaseFeeHeadroomBPS,
		SlowFeeMultiplierBPS:   policy.SlowFeeMultiplierBPS,
		NormalFeeMultiplierBPS: policy.NormalFeeMultiplierBPS,
		FastFeeMultiplierBPS:   policy.FastFeeMultiplierBPS,
		MaximumGasLimit:        policy.MaximumGasLimit,
		MaximumFeePerGasAtomic: policy.MaximumFeePerGasAtomic.String(),
		MaximumTotalFeeAtomic:  policy.MaximumTotalFeeAtomic.String(),
	})
	if err != nil {
		return "", err
	}

	sum := sha256.Sum256(canonical)
	return fmt.Sprintf("sha256:%x", sum), nil
}
