package bitcoinutxo

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
)

type stubEstimator struct {
	btcPerKvB float64
	err       error
	target    int
}

func (s *stubEstimator) EstimateSmartFee(
	_ context.Context, confirmationTarget int,
) (float64, error) {
	s.target = confirmationTarget
	return s.btcPerKvB, s.err
}

func policy() FeeRatePolicy {
	return FeeRatePolicy{ConfirmationTarget: 6, MinimumSatPerVByte: 2, MaximumSatPerVByte: 500}
}

// TestTheRateConversionIsRight. BTC/kvB to sat/vB is a factor of 100_000, and an
// error in it is silent: every rate would still look like a plausible number.
func TestTheRateConversionIsRight(t *testing.T) {
	for name, testCase := range map[string]struct {
		btcPerKvB float64
		want      int64
	}{
		// 0.00010000 BTC/kvB = 10000 sat/kvB = 10 sat/vB
		"ten sat per vbyte": {btcPerKvB: 0.0001, want: 10},
		// 0.00001000 BTC/kvB = 1000 sat/kvB = 1 sat/vB, below our floor of 2
		"below the floor is raised to it": {btcPerKvB: 0.00001, want: 2},
		"one hundred sat per vbyte":       {btcPerKvB: 0.001, want: 100},
	} {
		t.Run(name, func(t *testing.T) {
			rate, err := FeeRate(context.Background(), &stubEstimator{btcPerKvB: testCase.btcPerKvB}, policy())
			if err != nil {
				t.Fatalf("fee rate: %v", err)
			}
			if rate != testCase.want {
				t.Fatalf("got %d sat/vB, want %d", rate, testCase.want)
			}
		})
	}
}

// TestRoundingIsUpwards. A rate rounded DOWN can put a transaction below the relay
// floor, where it is not slow but refused by every node it is offered to — and the
// send reports success either way.
func TestRoundingIsUpwards(t *testing.T) {
	// 0.000015 BTC/kvB = 1.5 sat/vB. Rounded down that is 1; we want 2.
	rate, err := FeeRate(context.Background(), &stubEstimator{btcPerKvB: 0.000015},
		FeeRatePolicy{ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: 500})
	if err != nil {
		t.Fatalf("fee rate: %v", err)
	}
	if rate != 2 {
		t.Fatalf("1.5 sat/vB must round up to 2, got %d", rate)
	}
}

// TestNoEstimateIsAnErrorNotADefault.
//
// Core omits the feerate when it has insufficient data, which decodes to zero. A
// default substituted at that moment would be applied to every withdrawal in the
// window — and a freshly started or resyncing node is exactly when that happens.
func TestNoEstimateIsAnErrorNotADefault(t *testing.T) {
	for name, estimator := range map[string]*stubEstimator{
		"no data (zero)": {btcPerKvB: 0},
		"negative":       {btcPerKvB: -1},
		"NaN":            {btcPerKvB: math.NaN()},
		"infinite":       {btcPerKvB: math.Inf(1)},
		"node error":     {err: errors.New("connection refused")},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := FeeRate(context.Background(), estimator, policy())
			if !errors.Is(err, ErrFeeRateUnavailable) {
				t.Fatalf("got %v, want ErrFeeRateUnavailable", err)
			}
		})
	}
}

// TestAnAbsurdEstimateIsRefusedRatherThanClamped.
//
// The ceiling is not a clamp. An estimate this far out is evidence something is
// wrong with the node or the network, and quietly paying the maximum would hide
// it while still overpaying by an amount nobody authorised.
func TestAnAbsurdEstimateIsRefusedRatherThanClamped(t *testing.T) {
	// 0.05 BTC/kvB = 5000 sat/vB, ten times the ceiling.
	_, err := FeeRate(context.Background(), &stubEstimator{btcPerKvB: 0.05}, policy())
	if !errors.Is(err, ErrFeeRateOutOfPolicy) {
		t.Fatalf("got %v, want ErrFeeRateOutOfPolicy", err)
	}
}

// TestTheConfirmationTargetReachesTheNode. Without this the policy field could be
// ignored entirely and every test above would still pass.
func TestTheConfirmationTargetReachesTheNode(t *testing.T) {
	estimator := &stubEstimator{btcPerKvB: 0.0001}
	configured := policy()
	configured.ConfirmationTarget = 12
	if _, err := FeeRate(context.Background(), estimator, configured); err != nil {
		t.Fatalf("fee rate: %v", err)
	}
	if estimator.target != 12 {
		t.Fatalf("the node was asked for a %d block target, want 12", estimator.target)
	}
}

// TestAnUnusablePolicyIsRefusedBeforeTheNodeIsCalled. Core errors outside 1..1008
// blocks, and that error would be read as "no estimate available" rather than
// "you asked wrongly".
func TestAnUnusablePolicyIsRefusedBeforeTheNodeIsCalled(t *testing.T) {
	const badTarget = "bitcoin confirmation target must be between 1 and 1008 blocks"
	for _, test := range []struct {
		name       string
		configured FeeRatePolicy
		want       string
	}{
		{
			name:       "target too low",
			configured: FeeRatePolicy{ConfirmationTarget: 0, MinimumSatPerVByte: 2, MaximumSatPerVByte: 500},
			want:       badTarget,
		},
		{
			name:       "target too high",
			configured: FeeRatePolicy{ConfirmationTarget: 2000, MinimumSatPerVByte: 2, MaximumSatPerVByte: 500},
			want:       badTarget,
		},
		{
			name:       "floor below relay",
			configured: FeeRatePolicy{ConfirmationTarget: 6, MinimumSatPerVByte: 0, MaximumSatPerVByte: 500},
			want:       "bitcoin minimum fee rate must be at least 1 sat/vB",
		},
		{
			name:       "ceiling below floor",
			configured: FeeRatePolicy{ConfirmationTarget: 6, MinimumSatPerVByte: 10, MaximumSatPerVByte: 5},
			want:       "bitcoin maximum fee rate 5 is below the minimum 10",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			estimator := &stubEstimator{btcPerKvB: 0.0001}
			// It must be a configuration refusal, NOT ErrFeeRateUnavailable:
			// the lane waits on that one, and waiting never fixes a policy.
			_, err := FeeRate(context.Background(), estimator, test.configured)
			if err == nil || !strings.Contains(err.Error(), test.want) ||
				errors.Is(err, ErrFeeRateUnavailable) {
				t.Fatalf("%s: err = %v, want %q", test.name, err, test.want)
			}
			if estimator.target != 0 {
				t.Fatal("the node must not be called with an unusable policy")
			}
		})
	}
}
