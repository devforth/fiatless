package evmoutbound

import (
	"math/big"
	"regexp"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

func TestNetworkPolicyDigestIsDeterministic(t *testing.T) {
	t.Parallel()
	policy := digestTestNetworkPolicy()
	want, err := NetworkPolicyDigest(policy, models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatalf("digest policy: %v", err)
	}

	clone := policy.clone()
	got, err := NetworkPolicyDigest(clone, models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatalf("digest cloned policy: %v", err)
	}
	if got != want {
		t.Fatalf("digest changed across cloned big.Int values: got %q want %q", got, want)
	}
	if !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(got) {
		t.Fatalf("unexpected digest format %q", got)
	}
}

func TestNetworkPolicyDigestCoversEveryMaterialField(t *testing.T) {
	t.Parallel()
	base := digestTestNetworkPolicy()
	baseDigest, err := NetworkPolicyDigest(base, models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatalf("digest base policy: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*NetworkPolicy)
	}{
		{name: "gas headroom", mutate: func(policy *NetworkPolicy) { policy.GasHeadroomBPS++ }},
		{name: "base fee headroom", mutate: func(policy *NetworkPolicy) { policy.BaseFeeHeadroomBPS++ }},
		{name: "slow multiplier", mutate: func(policy *NetworkPolicy) { policy.SlowFeeMultiplierBPS++ }},
		{name: "normal multiplier", mutate: func(policy *NetworkPolicy) { policy.NormalFeeMultiplierBPS++ }},
		{name: "fast multiplier", mutate: func(policy *NetworkPolicy) { policy.FastFeeMultiplierBPS++ }},
		{name: "maximum gas limit", mutate: func(policy *NetworkPolicy) { policy.MaximumGasLimit++ }},
		{name: "maximum fee per gas", mutate: func(policy *NetworkPolicy) {
			policy.MaximumFeePerGasAtomic.Add(policy.MaximumFeePerGasAtomic, big.NewInt(1))
		}},
		{name: "maximum total fee", mutate: func(policy *NetworkPolicy) {
			policy.MaximumTotalFeeAtomic.Add(policy.MaximumTotalFeeAtomic, big.NewInt(1))
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			changed := base.clone()
			test.mutate(&changed)
			got, err := NetworkPolicyDigest(changed, models.WithdrawalFeePolicyNormal)
			if err != nil {
				t.Fatalf("digest changed policy: %v", err)
			}
			if got == baseDigest {
				t.Fatalf("digest did not cover %s", test.name)
			}
		})
	}
}

func TestNetworkPolicyDigestCoversFeeClass(t *testing.T) {
	t.Parallel()
	seen := make(map[string]models.WithdrawalFeePolicy)
	for _, feePolicy := range []models.WithdrawalFeePolicy{
		models.WithdrawalFeePolicySlow,
		models.WithdrawalFeePolicyNormal,
		models.WithdrawalFeePolicyFast,
	} {
		digest, err := NetworkPolicyDigest(digestTestNetworkPolicy(), feePolicy)
		if err != nil {
			t.Fatalf("digest %s policy: %v", feePolicy, err)
		}
		if previous, exists := seen[digest]; exists {
			t.Fatalf("fee policies %s and %s produced the same digest", previous, feePolicy)
		}
		seen[digest] = feePolicy
	}
}

func TestNetworkPolicyDigestRejectsInvalidInputs(t *testing.T) {
	t.Parallel()
	if _, err := NetworkPolicyDigest(NetworkPolicy{}, models.WithdrawalFeePolicyNormal); err == nil {
		t.Fatal("expected invalid network policy to be rejected")
	}
	if _, err := NetworkPolicyDigest(digestTestNetworkPolicy(), models.WithdrawalFeePolicy("turbo")); err == nil {
		t.Fatal("expected invalid fee policy to be rejected")
	}
}

func digestTestNetworkPolicy() NetworkPolicy {
	return NetworkPolicy{
		GasHeadroomBPS:         11_000,
		BaseFeeHeadroomBPS:     12_000,
		SlowFeeMultiplierBPS:   10_000,
		NormalFeeMultiplierBPS: 12_500,
		FastFeeMultiplierBPS:   15_000,
		MaximumGasLimit:        1_000_000,
		MaximumFeePerGasAtomic: big.NewInt(50_000_000_000),
		MaximumTotalFeeAtomic:  big.NewInt(5_000_000_000_000_000),
	}
}
