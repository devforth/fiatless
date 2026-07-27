package evmsweep

import (
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
)

func TestPolicySetValidatesAndDigestsDeterministically(t *testing.T) {
	entries := []AssetPolicy{
		{ChainID: 56, AssetKey: "native", MinimumSweepAmount: "0.01", RetainAmount: "0"},
		{ChainID: 1, AssetKey: "evm:erc20:0x1111111111111111111111111111111111111111", MinimumSweepAmount: "1", RetainAmount: "0"},
	}
	first, err := NewPolicySet(entries)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewPolicySet([]AssetPolicy{entries[1], entries[0]})
	if err != nil {
		t.Fatal(err)
	}
	decimals := 18
	_, firstDigest, err := first.resolve(EIP155Profile.Namespace, "56", "native", models.AssetStandardNative, &decimals)
	if err != nil {
		t.Fatal(err)
	}
	_, secondDigest, err := second.resolve(EIP155Profile.Namespace, "56", "native", models.AssetStandardNative, &decimals)
	if err != nil {
		t.Fatal(err)
	}
	if firstDigest != secondDigest || len(firstDigest) != len("sha256:")+64 ||
		!strings.HasPrefix(firstDigest, "sha256:") {
		t.Fatalf("policy digests = %q / %q", firstDigest, secondDigest)
	}
}

func TestPolicySetRejectsInvalidAndDuplicateEntries(t *testing.T) {
	valid := AssetPolicy{ChainID: 1, AssetKey: "native", MinimumSweepAmount: "0.01", RetainAmount: "0"}
	for name, mutate := range map[string]func(*AssetPolicy){
		"chain":   func(policy *AssetPolicy) { policy.ChainID = 0 },
		"key":     func(policy *AssetPolicy) { policy.AssetKey = " Native" },
		"minimum": func(policy *AssetPolicy) { policy.MinimumSweepAmount = "1.0" },
		"zero":    func(policy *AssetPolicy) { policy.MinimumSweepAmount = "0" },
		"retain":  func(policy *AssetPolicy) { policy.RetainAmount = "-1" },
	} {
		t.Run(name, func(t *testing.T) {
			entry := valid
			mutate(&entry)
			if _, err := NewPolicySet([]AssetPolicy{entry}); err == nil {
				t.Fatal("expected invalid sweep policy to be rejected")
			}
		})
	}
	if _, err := NewPolicySet([]AssetPolicy{valid, valid}); err == nil {
		t.Fatal("expected duplicate sweep policy to be rejected")
	}
}

func TestPolicySetFailsClosedForMissingOrExcessPrecision(t *testing.T) {
	set, err := NewPolicySet([]AssetPolicy{{
		ChainID: 1, AssetKey: "native", MinimumSweepAmount: "0.0000001", RetainAmount: "0",
	}})
	if err != nil {
		t.Fatal(err)
	}
	decimals := 6
	if _, _, err := set.resolve(EIP155Profile.Namespace, "1", "native", models.AssetStandardNative, &decimals); !errors.Is(err, ErrPolicyUnavailable) {
		t.Fatalf("excess-precision policy error = %v", err)
	}
	empty, err := NewPolicySet(nil)
	if err != nil {
		t.Fatal(err)
	}
	decimals = 18
	if _, _, err := empty.resolve(EIP155Profile.Namespace, "1", "native", models.AssetStandardNative, &decimals); !errors.Is(err, ErrPolicyUnavailable) {
		t.Fatalf("missing policy error = %v", err)
	}
}

func TestPolicySetRejectsValuesOutsideEVMAmountBounds(t *testing.T) {
	set, err := NewPolicySet([]AssetPolicy{{
		ChainID: 1, AssetKey: "native",
		MinimumSweepAmount: "115792089237316195423570985008687907853269984665640564039457584007913129639936",
		RetainAmount:       "0",
	}})
	if err != nil {
		t.Fatal(err)
	}
	decimals := 0
	if _, _, err := set.resolve(EIP155Profile.Namespace, "1", "native", models.AssetStandardNative, &decimals); !errors.Is(err, ErrPolicyUnavailable) {
		t.Fatalf("uint256-overflow policy error = %v", err)
	}

	bounded, err := NewPolicySet([]AssetPolicy{{
		ChainID: 1, AssetKey: "native", MinimumSweepAmount: "1", RetainAmount: "0",
	}})
	if err != nil {
		t.Fatal(err)
	}
	decimals = 256
	if _, _, err := bounded.resolve(EIP155Profile.Namespace, "1", "native", models.AssetStandardNative, &decimals); !errors.Is(err, ErrPolicyUnavailable) {
		t.Fatalf("out-of-schema decimals policy error = %v", err)
	}
}

func TestPolicySetNormalizesFreshnessAndDigestsEveryField(t *testing.T) {
	base := AssetPolicy{
		ChainID: 1, AssetKey: "native", MinimumSweepAmount: "1", RetainAmount: "0",
	}
	set, err := NewPolicySet([]AssetPolicy{base})
	if err != nil {
		t.Fatal(err)
	}
	decimals := 18
	resolved, baseDigest, err := set.resolve(
		base.namespaceOrDefault(), base.reference(), base.AssetKey,
		models.AssetStandardNative, &decimals,
	)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ObservationMaxAge != DefaultObservationMaxAge ||
		resolved.ReferenceMaxBlockGap != DefaultReferenceMaxBlockGap ||
		resolved.ProviderQuoteMaxAge != DefaultProviderQuoteMaxAge {
		t.Fatalf("freshness defaults were not normalized: %#v", resolved)
	}

	for name, mutate := range map[string]func(*AssetPolicy){
		"observation age": func(policy *AssetPolicy) { policy.ObservationMaxAge = 3 * time.Minute },
		"block gap":       func(policy *AssetPolicy) { policy.ReferenceMaxBlockGap = 24 },
		"quote age":       func(policy *AssetPolicy) { policy.ProviderQuoteMaxAge = 30 * time.Second },
	} {
		t.Run(name, func(t *testing.T) {
			changed := base
			mutate(&changed)
			changedSet, err := NewPolicySet([]AssetPolicy{changed})
			if err != nil {
				t.Fatal(err)
			}
			_, digest, err := changedSet.resolve(
				base.namespaceOrDefault(), base.reference(), base.AssetKey,
				models.AssetStandardNative, &decimals,
			)
			if err != nil {
				t.Fatal(err)
			}
			if digest == baseDigest {
				t.Fatalf("%s did not change sweep policy digest", name)
			}
		})
	}
}

func TestPolicySetRejectsUnsafeFreshness(t *testing.T) {
	base := AssetPolicy{
		ChainID: 1, AssetKey: "native", MinimumSweepAmount: "1", RetainAmount: "0",
	}
	for name, mutate := range map[string]func(*AssetPolicy){
		"negative observation": func(policy *AssetPolicy) { policy.ObservationMaxAge = -time.Second },
		"short observation":    func(policy *AssetPolicy) { policy.ObservationMaxAge = 14 * time.Second },
		"long observation":     func(policy *AssetPolicy) { policy.ObservationMaxAge = 10*time.Minute + time.Second },
		"negative block gap":   func(policy *AssetPolicy) { policy.ReferenceMaxBlockGap = -1 },
		"large block gap":      func(policy *AssetPolicy) { policy.ReferenceMaxBlockGap = 257 },
		"negative quote":       func(policy *AssetPolicy) { policy.ProviderQuoteMaxAge = -time.Second },
		"short quote":          func(policy *AssetPolicy) { policy.ProviderQuoteMaxAge = time.Second - 1 },
		"long quote":           func(policy *AssetPolicy) { policy.ProviderQuoteMaxAge = time.Minute + time.Second },
		"quote after observation": func(policy *AssetPolicy) {
			policy.ObservationMaxAge = 15 * time.Second
			policy.ProviderQuoteMaxAge = 16 * time.Second
		},
	} {
		t.Run(name, func(t *testing.T) {
			policy := base
			mutate(&policy)
			if _, err := NewPolicySet([]AssetPolicy{policy}); err == nil {
				t.Fatal("expected unsafe freshness policy to be rejected")
			}
		})
	}

	for name, policy := range map[string]AssetPolicy{
		"minimum bounds": {
			ChainID: 1, AssetKey: "native", MinimumSweepAmount: "1", RetainAmount: "0",
			ObservationMaxAge:    MinimumObservationMaxAge,
			ReferenceMaxBlockGap: MinimumReferenceMaxBlockGap,
			ProviderQuoteMaxAge:  MinimumProviderQuoteMaxAge,
		},
		"maximum bounds": {
			ChainID: 1, AssetKey: "native", MinimumSweepAmount: "1", RetainAmount: "0",
			ObservationMaxAge:    MaximumObservationMaxAge,
			ReferenceMaxBlockGap: MaximumReferenceMaxBlockGap,
			ProviderQuoteMaxAge:  MaximumProviderQuoteMaxAge,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewPolicySet([]AssetPolicy{policy}); err != nil {
				t.Fatalf("valid freshness boundary rejected: %v", err)
			}
		})
	}
}
