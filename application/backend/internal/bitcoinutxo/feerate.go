package bitcoinutxo

import (
	"context"
	"errors"
	"fmt"
	"math"
)

// FeeEstimator is the slice of the node this package needs. estimatesmartfee
// answers in BTC per kilovbyte as a float; it is a rate, not an amount, and
// FeeRate rounds it to an integer immediately.
type FeeEstimator interface {
	EstimateSmartFee(ctx context.Context, confirmationTarget int) (btcPerKvB float64, err error)
}

// FeeRatePolicy bounds what this deployment will pay. Below the minimum a
// transaction may never confirm, with no error anywhere; above the maximum we
// overpay by an amount nobody authorised, on the word of a node that may be
// misconfigured or compromised.
type FeeRatePolicy struct {
	// ConfirmationTarget is the block count within which the estimate should confirm.
	ConfirmationTarget int
	MinimumSatPerVByte int64
	MaximumSatPerVByte int64
}

// ErrFeeRateUnavailable means the node could not produce an estimate; the
// correct response is to wait, never to substitute a guess.
var ErrFeeRateUnavailable = errors.New("bitcoin fee estimate is unavailable")

// ErrFeeRateOutOfPolicy means the node's estimate exceeded the ceiling. It is
// not clamped: an estimate that far out is evidence something is wrong.
var ErrFeeRateOutOfPolicy = errors.New("bitcoin fee estimate is outside the configured policy")

// FeeRate returns a whole-satoshi-per-vbyte rate for the selector, rounded UP:
// a rate rounded down can fall below the relay floor.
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
	// Core omits the feerate entirely when it has insufficient data, which decodes
	// to zero. A zero rate is not a cheap transaction, it is no estimate at all.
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
	// The floor is clamped, unlike the ceiling: a quiet network needs little,
	// and paying our minimum is a small bounded overpayment for relay certainty.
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
