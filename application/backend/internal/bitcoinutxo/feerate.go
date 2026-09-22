package bitcoinutxo

import (
	"context"
	"errors"
	"fmt"
	"math"
)

type FeeEstimator interface {
	EstimateSmartFee(ctx context.Context, confirmationTarget int) (btcPerKvB float64, err error)
}

// Bounds the node's estimate: too low may never confirm; too high overpays on a possibly compromised node's word.
type FeeRatePolicy struct {
	ConfirmationTarget int
	MinimumSatPerVByte int64
	MaximumSatPerVByte int64
}

// Wait on this; never substitute a guessed rate.
var ErrFeeRateUnavailable = errors.New("bitcoin fee estimate is unavailable")

// Not clamped: an estimate above the ceiling is evidence something is wrong.
var ErrFeeRateOutOfPolicy = errors.New("bitcoin fee estimate is outside the configured policy")

// Rounds up: a rate rounded down can fall below the relay floor.
func FeeRate(ctx context.Context, estimator FeeEstimator, policy FeeRatePolicy) (int64, error) {
	if estimator == nil {
		return 0, errors.New("bitcoin fee rate requires a node estimator")
	}
	if err := policy.validate(); err != nil {
		return 0, err
	}

	btcPerKvB, err := estimator.EstimateSmartFee(ctx, policy.ConfirmationTarget)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrFeeRateUnavailable, err)
	}
	// Core omits feerate when it lacks data, which decodes to zero: no estimate, not a cheap one.
	if btcPerKvB <= 0 || math.IsNaN(btcPerKvB) || math.IsInf(btcPerKvB, 0) {
		return 0, fmt.Errorf("%w (node returned %v BTC/kvB)", ErrFeeRateUnavailable, btcPerKvB)
	}

	// BTC/kvB -> sat/vB: multiply by 100_000_000 sat/BTC, divide by 1000 vB/kvB.
	satPerVByte := int64(math.Ceil(btcPerKvB * 100_000))
	if satPerVByte <= 0 {
		return 0, fmt.Errorf("%w (%v BTC/kvB scaled to %d sat/vB)",
			ErrFeeRateUnavailable, btcPerKvB, satPerVByte)
	}

	if satPerVByte > policy.MaximumSatPerVByte {
		return 0, fmt.Errorf("%w: node estimated %d sat/vB, ceiling is %d",
			ErrFeeRateOutOfPolicy, satPerVByte, policy.MaximumSatPerVByte)
	}
	// The floor clamps, unlike the ceiling: paying our minimum is a small, bounded overpayment.
	if satPerVByte < policy.MinimumSatPerVByte {
		return policy.MinimumSatPerVByte, nil
	}
	return satPerVByte, nil
}

func (p FeeRatePolicy) validate() error {
	// Core accepts 1 to 1008 blocks; outside that its error would read as "no estimate".
	if p.ConfirmationTarget < 1 || p.ConfirmationTarget > 1008 {
		return fmt.Errorf(
			"bitcoin confirmation target must be between 1 and 1008 blocks, got %d",
			p.ConfirmationTarget)
	}
	if p.MinimumSatPerVByte < 1 {
		return errors.New(
			"bitcoin minimum fee rate must be at least 1 sat/vB, the network relay floor")
	}
	if p.MaximumSatPerVByte < p.MinimumSatPerVByte {
		return fmt.Errorf(
			"bitcoin maximum fee rate %d is below the minimum %d",
			p.MaximumSatPerVByte, p.MinimumSatPerVByte)
	}
	return nil
}
