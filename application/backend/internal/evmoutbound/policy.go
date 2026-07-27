package evmoutbound

import (
	"errors"
	"math/big"

	"fiatless/internal/models"
)

const (
	feeBasisPoints          = uint64(10_000)
	maximumFeeMultiplierBPS = uint64(100_000)
)

// NetworkPolicy is the deployment-approved monetary ceiling and pricing
// policy for one concrete EVM network. Atomic values are native-asset units.
type NetworkPolicy struct {
	GasHeadroomBPS         uint64
	BaseFeeHeadroomBPS     uint64
	SlowFeeMultiplierBPS   uint64
	NormalFeeMultiplierBPS uint64
	FastFeeMultiplierBPS   uint64
	MaximumGasLimit        uint64
	MaximumFeePerGasAtomic *big.Int
	MaximumTotalFeeAtomic  *big.Int
}

func (policy NetworkPolicy) Validate() error {
	for _, value := range []uint64{
		policy.GasHeadroomBPS,
		policy.BaseFeeHeadroomBPS,
		policy.SlowFeeMultiplierBPS,
		policy.NormalFeeMultiplierBPS,
		policy.FastFeeMultiplierBPS,
	} {
		if value < feeBasisPoints || value > maximumFeeMultiplierBPS {
			return errors.New("invalid EVM outbound fee multiplier")
		}
	}
	if policy.MaximumGasLimit == 0 ||
		!positiveUint256Value(policy.MaximumFeePerGasAtomic) ||
		!positiveUint256Value(policy.MaximumTotalFeeAtomic) {
		return errors.New("invalid EVM outbound fee ceiling")
	}
	if policy.SlowFeeMultiplierBPS > policy.NormalFeeMultiplierBPS ||
		policy.NormalFeeMultiplierBPS > policy.FastFeeMultiplierBPS {
		return errors.New("invalid EVM outbound fee policy ordering")
	}
	return nil
}

func (policy NetworkPolicy) clone() NetworkPolicy {
	policy.MaximumFeePerGasAtomic = new(big.Int).Set(policy.MaximumFeePerGasAtomic)
	policy.MaximumTotalFeeAtomic = new(big.Int).Set(policy.MaximumTotalFeeAtomic)
	return policy
}

func (policy NetworkPolicy) multiplier(feePolicy models.WithdrawalFeePolicy) (uint64, error) {
	switch feePolicy {
	case models.WithdrawalFeePolicySlow:
		return policy.SlowFeeMultiplierBPS, nil
	case models.WithdrawalFeePolicyNormal:
		return policy.NormalFeeMultiplierBPS, nil
	case models.WithdrawalFeePolicyFast:
		return policy.FastFeeMultiplierBPS, nil
	default:
		return 0, errors.New("invalid durable EVM fee policy")
	}
}

func (policy NetworkPolicy) gasLimit(estimate uint64) (uint64, error) {
	if estimate == 0 {
		return 0, errors.New("invalid EVM gas estimate")
	}
	scaled := scaleUint64Ceiling(estimate, policy.GasHeadroomBPS)
	if !scaled.IsUint64() {
		return 0, errors.New("EVM gas estimate overflow")
	}
	limit := scaled.Uint64()
	if limit == 0 || limit > policy.MaximumGasLimit {
		return 0, errors.New("EVM gas limit exceeds configured ceiling")
	}
	return limit, nil
}

func (policy NetworkPolicy) fee(value *big.Int, multiplier uint64) (*big.Int, error) {
	if !positiveUint256Value(value) {
		return nil, errors.New("invalid EVM fee observation")
	}
	scaled := scaleBigIntCeiling(value, multiplier)
	if !positiveUint256Value(scaled) || scaled.Cmp(policy.MaximumFeePerGasAtomic) > 0 {
		return nil, errors.New("EVM fee per gas exceeds configured ceiling")
	}
	return scaled, nil
}

func (policy NetworkPolicy) validateTotalFee(gasLimit uint64, price *big.Int) error {
	total := new(big.Int).Mul(new(big.Int).SetUint64(gasLimit), price)
	if !positiveUint256Value(total) || total.Cmp(policy.MaximumTotalFeeAtomic) > 0 {
		return errors.New("EVM total fee exceeds configured ceiling")
	}
	return nil
}

func positiveUint256Value(value *big.Int) bool {
	return value != nil && value.Sign() > 0 && value.BitLen() <= 256
}

func scaleUint64Ceiling(value, basisPoints uint64) *big.Int {
	return scaleBigIntCeiling(new(big.Int).SetUint64(value), basisPoints)
}

func scaleBigIntCeiling(value *big.Int, basisPoints uint64) *big.Int {
	numerator := new(big.Int).Mul(new(big.Int).Set(value), new(big.Int).SetUint64(basisPoints))
	numerator.Add(numerator, new(big.Int).SetUint64(feeBasisPoints-1))
	return numerator.Div(numerator, new(big.Int).SetUint64(feeBasisPoints))
}
