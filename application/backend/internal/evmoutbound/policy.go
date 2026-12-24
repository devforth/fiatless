package evmoutbound

import (
	"errors"
	"math"
	"math/big"

	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/ethereum/go-ethereum/params"
)

const (
	feeBasisPoints          = uint64(10_000)
	maximumFeeMultiplierBPS = uint64(100_000)
	// A recipient that empties its balance turns its write into a cold one from zero: the whole write, so a proxy's 1/64 fits.
	tokenRecipientAllowance = params.SstoreSetGasEIP2200 + params.ColdSloadCostEIP2929
)

// The estimation every policy starts from: the gas estimate +20%, twice the head block's base fee (Ethereum's passed 1.5x
// within 25 blocks 6.8% of the time and 2x 1.7%, 4096 blocks to 2026-10-13), the priority fee at 1x, 1.2x or 1.5x.
const (
	DefaultGasHeadroomBPS         = 12_000
	DefaultBaseFeeHeadroomBPS     = 20_000
	DefaultSlowFeeMultiplierBPS   = 10_000
	DefaultNormalFeeMultiplierBPS = 12_000
	DefaultFastFeeMultiplierBPS   = 15_000
)

// The reviewed ceilings of the built-in networks, a testnet at its mainnet's. A token payout signs about 86,000 gas at
// most (measured 2026-11-12), so 200,000 leaves room; a payout priced past either fee ceiling waits for the fee to fall,
// so a payout spends at most 0.005 ETH or 0.001 BNB, and the treasury keeps that much aside for each.
func DefaultPolicy(chainID int64) (NetworkPolicy, bool) {
	var perGas, total int64
	switch chainID {
	case 1, 11155111:
		perGas, total = 50_000_000_000, 5_000_000_000_000_000
	case 56, 97:
		perGas, total = 5_000_000_000, 1_000_000_000_000_000
	default:
		// No generic default: a ceiling in one chain's wei blocks or overspends on another.
		return NetworkPolicy{}, false
	}
	return WithEstimationDefaults(200_000, big.NewInt(perGas), big.NewInt(total)), true
}

// A policy of these ceilings with the default estimation.
func WithEstimationDefaults(maximumGasLimit uint64, maximumFeePerGas, maximumTotalFee *big.Int) NetworkPolicy {
	return NetworkPolicy{
		GasHeadroomBPS: DefaultGasHeadroomBPS, BaseFeeHeadroomBPS: DefaultBaseFeeHeadroomBPS,
		SlowFeeMultiplierBPS: DefaultSlowFeeMultiplierBPS, NormalFeeMultiplierBPS: DefaultNormalFeeMultiplierBPS,
		FastFeeMultiplierBPS: DefaultFastFeeMultiplierBPS, MaximumGasLimit: maximumGasLimit,
		MaximumFeePerGasAtomic: maximumFeePerGas, MaximumTotalFeeAtomic: maximumTotalFee,
	}
}

// The three ceilings as an operator writes them, in the chain's gas and its native wei, with the default estimation.
func CeilingsPolicy(gasLimit uint64, perGas, total string) (NetworkPolicy, error) {
	if gasLimit == 0 || gasLimit > math.MaxInt64 {
		return NetworkPolicy{}, errors.New("maximum_gas_limit must be a whole number of gas above 0")
	}
	maximumFeePerGas, ok := new(big.Int).SetString(perGas, 10)
	if !ok || maximumFeePerGas.String() != perGas || maximumFeePerGas.Sign() <= 0 || maximumFeePerGas.BitLen() > 256 {
		return NetworkPolicy{}, errors.New("maximum_fee_per_gas_atomic must be a whole number of wei above 0")
	}
	maximumTotalFee, ok := new(big.Int).SetString(total, 10)
	if !ok || maximumTotalFee.String() != total || maximumTotalFee.Sign() <= 0 || maximumTotalFee.BitLen() > 256 {
		return NetworkPolicy{}, errors.New("maximum_total_fee_atomic must be a whole number of wei above 0")
	}
	return WithEstimationDefaults(gasLimit, maximumFeePerGas, maximumTotalFee), nil
}

// Atomic values are native-asset units.
type NetworkPolicy struct {
	GasHeadroomBPS         uint64
	BaseFeeHeadroomBPS     uint64
	SlowFeeMultiplierBPS   uint64
	NormalFeeMultiplierBPS uint64
	FastFeeMultiplierBPS   uint64
	MaximumGasLimit        uint64
	MaximumFeePerGasAtomic *big.Int
	MaximumTotalFeeAtomic  *big.Int
	tokenTransfer          bool
	newHolderGas           uint64
}

// ForTokenTransfer prices an ERC-20 transfer whose recipient may hold none of the token by the time it lands: its gas
// limit is at least the estimate plus tokenRecipientAllowance, and at least newHolderGas with the headroom, the same
// transfer's estimate into an address that holds none (0 when the token refuses one).
func (policy NetworkPolicy) ForTokenTransfer(newHolderGas uint64) NetworkPolicy {
	policy.tokenTransfer, policy.newHolderGas = true, newHolderGas
	return policy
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
	if policy.tokenTransfer {
		allowance := new(big.Int).Add(new(big.Int).SetUint64(estimate), new(big.Int).SetUint64(tokenRecipientAllowance))
		for _, floor := range []*big.Int{allowance, scaleUint64Ceiling(policy.newHolderGas, policy.GasHeadroomBPS)} {
			if scaled.Cmp(floor) < 0 {
				scaled = floor
			}
		}
	}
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
