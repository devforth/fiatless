package evmoutbound

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

func TestNetworkPolicyFeeClassesHeadroomAndCaps(t *testing.T) {
	t.Parallel()
	policy := testOutboundPolicy()
	if err := policy.Validate(); err != nil {
		t.Fatalf("validate policy: %v", err)
	}
	for _, test := range []struct {
		name       string
		feePolicy  models.WithdrawalFeePolicy
		multiplier uint64
		want       int64
	}{
		{name: "slow", feePolicy: models.WithdrawalFeePolicySlow, multiplier: 10_000, want: 1_000},
		{name: "normal", feePolicy: models.WithdrawalFeePolicyNormal, multiplier: 12_500, want: 1_250},
		{name: "fast", feePolicy: models.WithdrawalFeePolicyFast, multiplier: 15_000, want: 1_500},
	} {
		t.Run(test.name, func(t *testing.T) {
			multiplier, err := policy.multiplier(test.feePolicy)
			if err != nil || multiplier != test.multiplier {
				t.Fatalf("multiplier = %d, %v; want %d", multiplier, err, test.multiplier)
			}
			fee, err := policy.fee(big.NewInt(1_000), multiplier)
			if err != nil || !fee.IsInt64() || fee.Int64() != test.want {
				t.Fatalf("fee = %v, %v; want %d", fee, err, test.want)
			}
		})
	}

	gas, err := policy.gasLimit(21_001)
	if err != nil || gas != 25_202 {
		t.Fatalf("gas with headroom = %d, %v; want 25202", gas, err)
	}
	if err := policy.validateTotalFee(gas, big.NewInt(1_500)); err != nil {
		t.Fatalf("valid total fee: %v", err)
	}

	policy.MaximumTotalFeeAtomic = big.NewInt(1)
	if err := policy.validateTotalFee(gas, big.NewInt(1_500)); err == nil {
		t.Fatal("total fee above ceiling was admitted")
	}
}

// The reviewed ceilings to the wei, as they bound what one payout may burn. They fit the dearest sends measured on
// Ethereum after the Amsterdam fork: ETH to a new address, and LEO to a new holder. BSC has not forked.
func TestTheBuiltInCeilingsAreTheReviewedOnesAndFitTheirNetworksDearestSend(t *testing.T) {
	t.Parallel()
	const ethereum, bsc = "800000 gas, 50000000000 a gas, 5000000000000000", "200000 gas, 5000000000 a gas, 1000000000000000"
	for chainID, ceilings := range map[int64]string{1: ethereum, 11155111: ethereum, 56: bsc, 97: bsc} {
		policy, ok := DefaultPolicy(chainID)
		if !ok {
			t.Fatalf("chain %d has no default", chainID)
		}
		if got := fmt.Sprintf("%d gas, %s a gas, %s", policy.MaximumGasLimit, policy.MaximumFeePerGasAtomic,
			policy.MaximumTotalFeeAtomic); got != ceilings {
			t.Errorf("chain %d starts from %s, want %s", chainID, got, ceilings)
		}
		fits := ceilings == ethereum
		for estimate, want := range map[uint64]uint64{207_391: 248_870, 610_062: 732_075} {
			gas, err := policy.gasLimit(estimate)
			if fits && (err != nil || gas != want) {
				t.Errorf("chain %d signs %d gas for an estimate of %d (%v), want %d", chainID, gas, estimate, err, want)
			}
			if !fits && !errors.Is(err, ErrFeeOverCeiling) {
				t.Errorf("chain %d signs %d gas for an estimate of %d (%v), want it refused", chainID, gas, estimate, err)
			}
		}
	}
}

func TestNetworkPolicyRejectsUnsafeConfiguration(t *testing.T) {
	t.Parallel()
	valid := testOutboundPolicy()
	const (
		badMultiplier = "invalid EVM outbound fee multiplier"
		badCeiling    = "invalid EVM outbound fee ceiling"
	)
	tests := []struct {
		name   string
		mutate func(*NetworkPolicy)
		want   string
	}{
		{name: "headroom below one", mutate: func(p *NetworkPolicy) { p.GasHeadroomBPS = 9_999 }, want: badMultiplier},
		{name: "multiplier above bound", mutate: func(p *NetworkPolicy) { p.FastFeeMultiplierBPS = 100_001 }, want: badMultiplier},
		// In range individually; only the slow <= normal <= fast ordering catches it.
		{name: "fee classes out of order", mutate: func(p *NetworkPolicy) { p.SlowFeeMultiplierBPS = 20_000 }, want: "invalid EVM outbound fee policy ordering"},
		{name: "zero gas ceiling", mutate: func(p *NetworkPolicy) { p.MaximumGasLimit = 0 }, want: badCeiling},
		{name: "zero fee ceiling", mutate: func(p *NetworkPolicy) { p.MaximumFeePerGasAtomic = new(big.Int) }, want: badCeiling},
		{name: "missing total ceiling", mutate: func(p *NetworkPolicy) { p.MaximumTotalFeeAtomic = nil }, want: badCeiling},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			policy := valid.clone()
			test.mutate(&policy)
			err := policy.Validate()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("%s: err = %v, want %q", test.name, err, test.want)
			}
		})
	}
}
