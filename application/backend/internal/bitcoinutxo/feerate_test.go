package bitcoinutxo

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
)

type stubEstimator struct {
	satPerKvB int64
	err       error
	target    int
}

func (s *stubEstimator) EstimateSmartFee(
	_ context.Context, confirmationTarget int,
) (int64, error) {
	s.target = confirmationTarget
	return s.satPerKvB, s.err
}

func policy() FeeRatePolicy {
	return FeeRatePolicy{ConfirmationTarget: 6, MinimumSatPerVByte: 2, MaximumSatPerVByte: 500}
}

func TestTheRateConversionIsRight(t *testing.T) {
	for name, testCase := range map[string]struct {
		satPerKvB int64
		want      int64
	}{
		"ten sat per vbyte":               {satPerKvB: 10_000, want: 10},
		"below the floor is raised to it": {satPerKvB: 1_000, want: 2},
		"one hundred sat per vbyte":       {satPerKvB: 100_000, want: 100},
	} {
		t.Run(name, func(t *testing.T) {
			rate, err := FeeRate(context.Background(), &stubEstimator{satPerKvB: testCase.satPerKvB}, policy())
			if err != nil {
				t.Fatalf("fee rate: %v", err)
			}
			if rate != testCase.want {
				t.Fatalf("got %d sat/vB, want %d", rate, testCase.want)
			}
		})
	}
}

func TestRoundingIsUpwards(t *testing.T) {
	// 1.5 sat/vB: rounded down is 1, up is 2.
	rate, err := FeeRate(context.Background(), &stubEstimator{satPerKvB: 1_500},
		FeeRatePolicy{ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: 500})
	if err != nil {
		t.Fatalf("fee rate: %v", err)
	}
	if rate != 2 {
		t.Fatalf("1.5 sat/vB must round up to 2, got %d", rate)
	}
}

func TestNoEstimateIsAnErrorNotADefault(t *testing.T) {
	for name, estimator := range map[string]*stubEstimator{
		"no data (zero)": {satPerKvB: 0},
		"negative":       {satPerKvB: -1},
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

func TestAnAbsurdEstimateIsRefusedRatherThanClamped(t *testing.T) {
	_, err := FeeRate(context.Background(), &stubEstimator{satPerKvB: 5_000_000}, policy())
	if !errors.Is(err, ErrFeeRateOutOfPolicy) {
		t.Fatalf("got %v, want ErrFeeRateOutOfPolicy", err)
	}
	// The largest estimate is refused too, never wrapped round to below the floor.
	if rate, err := FeeRate(context.Background(), &stubEstimator{satPerKvB: math.MaxInt64}, policy()); rate != 0 ||
		!errors.Is(err, ErrFeeRateOutOfPolicy) {
		t.Fatalf("the largest estimate = %d, %v; want ErrFeeRateOutOfPolicy", rate, err)
	}
}

// The rates a float conversion read one above the node's (0.00051 BTC/kvB as 52 sat/vB) and the edges of a sat/vB:
// each is the exact ceiling, and a ceiling equal to the node's rate takes it.
func TestEachRateIsTheExactCeilingOfTheNodes(t *testing.T) {
	for satPerKvB, want := range map[int64]int64{
		1: 1, 999: 1, 1_000: 1, 1_001: 2, 51_000: 51, 102_000: 102, 103_000: 103, 111_000: 111, 119_000: 119,
		127_000: 127,
	} {
		rate, err := FeeRate(context.Background(), &stubEstimator{satPerKvB: satPerKvB},
			FeeRatePolicy{ConfirmationTarget: 6, MinimumSatPerVByte: 1, MaximumSatPerVByte: want})
		if err != nil || rate != want {
			t.Errorf("%d sat/kvB under a %d sat/vB ceiling = %d, %v; want %d", satPerKvB, want, rate, err, want)
		}
	}
}

func TestTheConfirmationTargetReachesTheNode(t *testing.T) {
	estimator := &stubEstimator{satPerKvB: 10_000}
	configured := policy()
	configured.ConfirmationTarget = 12
	if _, err := FeeRate(context.Background(), estimator, configured); err != nil {
		t.Fatalf("fee rate: %v", err)
	}
	if estimator.target != 12 {
		t.Fatalf("the node was asked for a %d block target, want 12", estimator.target)
	}
}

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
			estimator := &stubEstimator{satPerKvB: 10_000}
			// Not ErrFeeRateUnavailable: the lane waits on that, and waiting never fixes a policy.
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
