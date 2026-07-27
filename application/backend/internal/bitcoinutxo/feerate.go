package bitcoinutxo

import (
	"context"
	"errors"
	"fmt"
	"math"
)

// FeeEstimator is the slice of the node this package needs.
//
// Bitcoin Core's estimatesmartfee answers in BTC per KILOVBYTE as a float, which
// is the only form it offers — there is no integer variant. That float is a RATE,
// not an amount, so carrying it as a float to the one place it is converted is
// safe in a way that a float BTC amount never is: the conversion below rounds up
// to an integer immediately and nothing downstream sees a fraction.
type FeeEstimator interface {
	EstimateSmartFee(ctx context.Context, confirmationTarget int) (btcPerKvB float64, err error)
}

// FeeRatePolicy bounds what this deployment will pay.
//
// Both bounds are load-bearing and neither is a tuning knob:
//
//   - Below MinimumSatPerVByte a transaction sits in the mempool and may never
//     confirm. For a withdrawal that is stuck customer money, and it produces no
//     error anywhere — the send succeeded, it simply never happened.
//   - Above MaximumSatPerVByte we are overpaying by an amount nobody authorised.
//     The estimate comes from a node, and a node that is misconfigured, buggy or
//     compromised can return an absurd number. A ceiling turns "quietly pay 5000
//     sat/vB" into a refusal an operator sees.
type FeeRatePolicy struct {
	// ConfirmationTarget is the number of blocks within which the estimate should
	// get a transaction confirmed.
	ConfirmationTarget int
	MinimumSatPerVByte int64
	MaximumSatPerVByte int64
}

// ErrFeeRateUnavailable means the node could not produce an estimate.
//
// It is distinct because the correct response is to WAIT, never to substitute a
// guess. A freshly started or resyncing node has no fee data, and a default
// plugged in at that moment would be applied to every withdrawal in the window.
var ErrFeeRateUnavailable = errors.New("bitcoin fee estimate is unavailable")

// ErrFeeRateOutOfPolicy means the node's estimate exceeded the configured
// ceiling. This is deliberately not clamped down to the maximum: an estimate that
// far out is evidence something is wrong with the node or the network, and
// silently paying the ceiling would hide it.
var ErrFeeRateOutOfPolicy = errors.New("bitcoin fee estimate is outside the configured policy")

// FeeRate returns a whole-satoshi-per-vbyte rate for the selector.
//
// Rounding is UP, always. A rate rounded down can put a transaction below the
// relay floor, where it is not merely slow but refused outright by every node it
// is offered to; rounding up costs a fraction of a satoshi per vbyte.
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
	// The floor IS clamped, unlike the ceiling. An estimate below the floor means
	// the network is quiet and the node is right that little is needed; paying our
	// own minimum is a small, bounded overpayment that buys relay certainty.
	if satPerVByte < policy.MinimumSatPerVByte {
		return policy.MinimumSatPerVByte, nil
	}
	return satPerVByte, nil
}

func (p FeeRatePolicy) validate() error {
	// Core accepts 1 to 1008 blocks. Outside that it errors, and an error here
	// would be read as "no estimate available" rather than "you asked wrongly".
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
