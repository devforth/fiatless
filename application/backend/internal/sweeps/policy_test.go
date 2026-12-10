package sweeps

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

func TestPolicySetValidatesAndDigestsDeterministically(t *testing.T) {
	t.Parallel()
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
	_, firstDigest, err := first.Resolve(EIP155Profile.Namespace, "56", "native", models.AssetStandardNative, &decimals)
	if err != nil {
		t.Fatal(err)
	}
	_, secondDigest, err := second.Resolve(EIP155Profile.Namespace, "56", "native", models.AssetStandardNative, &decimals)
	if err != nil {
		t.Fatal(err)
	}
	if firstDigest != secondDigest || len(firstDigest) != len("sha256:")+64 ||
		!strings.HasPrefix(firstDigest, "sha256:") {
		t.Fatalf("policy digests = %q / %q", firstDigest, secondDigest)
	}
}

func TestPolicySetRejectsInvalidAndDuplicateEntries(t *testing.T) {
	t.Parallel()
	valid := AssetPolicy{ChainID: 1, AssetKey: "native", MinimumSweepAmount: "0.01", RetainAmount: "0"}
	for _, test := range []struct {
		name   string
		mutate func(*AssetPolicy)
		want   string
	}{
		{
			name:   "chain",
			mutate: func(policy *AssetPolicy) { policy.ChainID = 0 },
			want:   "EIP-155 sweep policy requires a positive chain ID",
		},
		{
			name:   "key",
			mutate: func(policy *AssetPolicy) { policy.AssetKey = " Native" },
			want:   "asset key must be canonical non-empty text",
		},
		{
			name:   "minimum",
			mutate: func(policy *AssetPolicy) { policy.MinimumSweepAmount = "1.0" },
			want:   "minimum sweep amount must be a positive canonical decimal",
		},
		{
			name:   "zero",
			mutate: func(policy *AssetPolicy) { policy.MinimumSweepAmount = "0" },
			want:   "minimum sweep amount must be a positive canonical decimal",
		},
		{
			name:   "retain",
			mutate: func(policy *AssetPolicy) { policy.RetainAmount = "-1" },
			want:   "retain amount must be a non-negative canonical decimal",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			entry := valid
			test.mutate(&entry)
			_, err := NewPolicySet([]AssetPolicy{entry})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("NewPolicySet() error = %v, want %q", err, test.want)
			}
		})
	}
	_, err := NewPolicySet([]AssetPolicy{valid, valid})
	if err == nil || !strings.Contains(err.Error(), "duplicate sweep policy for network") {
		t.Fatalf("a duplicated policy gave %v, want the duplicate refusal", err)
	}
}

func TestPolicySetFailsClosedForMissingOrExcessPrecision(t *testing.T) {
	t.Parallel()
	set, err := NewPolicySet([]AssetPolicy{{
		ChainID: 1, AssetKey: "native", MinimumSweepAmount: "0.0000001", RetainAmount: "0",
	}})
	if err != nil {
		t.Fatal(err)
	}
	decimals := 6
	if _, _, err := set.Resolve(EIP155Profile.Namespace, "1", "native", models.AssetStandardNative, &decimals); !errors.Is(err, ErrPolicyUnavailable) {
		t.Fatalf("excess-precision policy error = %v", err)
	}
	empty, err := NewPolicySet(nil)
	if err != nil {
		t.Fatal(err)
	}
	decimals = 18
	if _, _, err := empty.Resolve(EIP155Profile.Namespace, "1", "native", models.AssetStandardNative, &decimals); !errors.Is(err, ErrPolicyUnavailable) {
		t.Fatalf("missing policy error = %v", err)
	}
}

func TestPolicySetRejectsValuesOutsideEVMAmountBounds(t *testing.T) {
	t.Parallel()
	set, err := NewPolicySet([]AssetPolicy{{
		ChainID: 1, AssetKey: "native",
		MinimumSweepAmount: "115792089237316195423570985008687907853269984665640564039457584007913129639936",
		RetainAmount:       "0",
	}})
	if err != nil {
		t.Fatal(err)
	}
	decimals := 0
	if _, _, err := set.Resolve(EIP155Profile.Namespace, "1", "native", models.AssetStandardNative, &decimals); !errors.Is(err, ErrPolicyUnavailable) {
		t.Fatalf("uint256-overflow policy error = %v", err)
	}

	bounded, err := NewPolicySet([]AssetPolicy{{
		ChainID: 1, AssetKey: "native", MinimumSweepAmount: "1", RetainAmount: "0",
	}})
	if err != nil {
		t.Fatal(err)
	}
	decimals = 256
	if _, _, err := bounded.Resolve(EIP155Profile.Namespace, "1", "native", models.AssetStandardNative, &decimals); !errors.Is(err, ErrPolicyUnavailable) {
		t.Fatalf("out-of-schema decimals policy error = %v", err)
	}
}

func TestPolicySetNormalizesFreshnessAndDigestsEveryField(t *testing.T) {
	t.Parallel()
	base := AssetPolicy{
		ChainID: 1, AssetKey: "native", MinimumSweepAmount: "1", RetainAmount: "0",
	}
	set, err := NewPolicySet([]AssetPolicy{base})
	if err != nil {
		t.Fatal(err)
	}
	decimals := 18
	resolved, baseDigest, err := set.Resolve(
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
			_, digest, err := changedSet.Resolve(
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
	t.Parallel()
	base := AssetPolicy{
		ChainID: 1, AssetKey: "native", MinimumSweepAmount: "1", RetainAmount: "0",
	}
	const (
		observationBound = "observation maximum age must be between"
		blockGapBound    = "reference maximum block gap must be between"
		quoteBound       = "provider quote maximum age must be between"
	)
	for _, test := range []struct {
		name   string
		mutate func(*AssetPolicy)
		want   string
	}{
		{"negative observation", func(p *AssetPolicy) { p.ObservationMaxAge = -time.Second }, observationBound},
		{"short observation", func(p *AssetPolicy) { p.ObservationMaxAge = 14 * time.Second }, observationBound},
		{"long observation", func(p *AssetPolicy) { p.ObservationMaxAge = 10*time.Minute + time.Second }, observationBound},
		{"negative block gap", func(p *AssetPolicy) { p.ReferenceMaxBlockGap = -1 }, blockGapBound},
		{"large block gap", func(p *AssetPolicy) { p.ReferenceMaxBlockGap = 257 }, blockGapBound},
		{"negative quote", func(p *AssetPolicy) { p.ProviderQuoteMaxAge = -time.Second }, quoteBound},
		{"short quote", func(p *AssetPolicy) { p.ProviderQuoteMaxAge = time.Second - 1 }, quoteBound},
		{"long quote", func(p *AssetPolicy) { p.ProviderQuoteMaxAge = time.Minute + time.Second }, quoteBound},
		{
			name: "quote after observation",
			mutate: func(p *AssetPolicy) {
				p.ObservationMaxAge = 15 * time.Second
				p.ProviderQuoteMaxAge = 16 * time.Second
			},
			want: "provider quote maximum age must not exceed observation maximum age",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy := base
			test.mutate(&policy)
			_, err := NewPolicySet([]AssetPolicy{policy})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("NewPolicySet() error = %v, want %q", err, test.want)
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

// A policy amount scales by an asset's 0 to 255 decimals only: 2^32+6 would wrap to 6.
func TestPolicyAmountDecimalsOutsideTheirRangeAreRefused(t *testing.T) {
	t.Parallel()
	for decimals, want := range map[int]error{6: nil, -1: ErrPolicyUnavailable, 256: ErrPolicyUnavailable, 1<<32 + 6: ErrPolicyUnavailable} {
		if _, err := PolicyAmountAtomic("1", decimals); !errors.Is(err, want) {
			t.Errorf("%d decimals: %v, want %v", decimals, err, want)
		}
	}
}
