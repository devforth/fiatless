package sweeps

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
)

const (
	// Hashed into every policy digest: widening the canonical form must bump it.
	sweepPolicySchemaVersion = 3

	// Block gaps are per family, in the scanner's unit (blocks, Solana slots, XRPL ledgers): used for untimed blocks.
	DefaultObservationMaxAge    = 2 * time.Minute
	MinimumObservationMaxAge    = 15 * time.Second
	MaximumObservationMaxAge    = 10 * time.Minute
	DefaultReferenceMaxBlockGap = int64(12)
	TronReferenceMaxBlockGap    = int64(20)
	SolanaReferenceMaxBlockGap  = int64(150)
	XRPLReferenceMaxBlockGap    = int64(30)
	MinimumReferenceMaxBlockGap = int64(1)
	MaximumReferenceMaxBlockGap = int64(256)
	DefaultProviderQuoteMaxAge  = 15 * time.Second
	MinimumProviderQuoteMaxAge  = time.Second
	MaximumProviderQuoteMaxAge  = time.Minute
)

// Amounts are canonical display-unit strings, not atomic units.
type AssetPolicy struct {
	// Empty means "eip155".
	Namespace string
	// The EIP-155 replay fence, not a network id: must be zero off eip155.
	ChainID int64
	// Non-EIP-155 only; empty for eip155, where ChainID derives it.
	Reference            string
	AssetKey             string
	MinimumSweepAmount   string
	RetainAmount         string
	ObservationMaxAge    time.Duration
	ReferenceMaxBlockGap int64
	ProviderQuoteMaxAge  time.Duration
}

type policyKey struct {
	namespace string
	reference string
	assetKey  string
}

// The zero value is a safe disabled set: nothing can be queued or claimed.
type PolicySet struct{ entries map[policyKey]AssetPolicy }

func NewPolicySet(entries []AssetPolicy) (PolicySet, error) {
	set := PolicySet{entries: make(map[policyKey]AssetPolicy, len(entries))}
	for index, entry := range entries {
		entry = entry.normalized()
		if err := entry.validate(); err != nil {
			return PolicySet{}, fmt.Errorf("validate EVM sweep policy %d: %w", index, err)
		}
		key := policyKey{
			namespace: entry.namespaceOrDefault(),
			reference: entry.reference(),
			assetKey:  entry.AssetKey,
		}
		if _, duplicate := set.entries[key]; duplicate {
			return PolicySet{}, fmt.Errorf(
				"duplicate sweep policy for network %s:%s asset %q",
				key.namespace, key.reference, entry.AssetKey,
			)
		}
		set.entries[key] = entry
	}
	return set, nil
}

func (p AssetPolicy) normalized() AssetPolicy {
	if p.ObservationMaxAge == 0 {
		p.ObservationMaxAge = DefaultObservationMaxAge
	}
	if p.ReferenceMaxBlockGap == 0 {
		p.ReferenceMaxBlockGap = DefaultReferenceMaxBlockGap
	}
	if p.ProviderQuoteMaxAge == 0 {
		p.ProviderQuoteMaxAge = DefaultProviderQuoteMaxAge
	}
	return p
}

func (p AssetPolicy) reference() string {
	if p.namespaceOrDefault() == EIP155Profile.Namespace {
		return strconv.FormatInt(p.ChainID, 10)
	}
	return p.Reference
}

func (p AssetPolicy) namespaceOrDefault() string {
	if p.Namespace == "" {
		return EIP155Profile.Namespace
	}
	return p.Namespace
}

func (p AssetPolicy) validateProtocol() error {
	profile, err := ProfileFor(p.namespaceOrDefault())
	if err != nil {
		return err
	}
	if profile.Namespace == EIP155Profile.Namespace {
		if p.ChainID <= 0 {
			return errors.New("EIP-155 sweep policy requires a positive chain ID")
		}
		if p.Reference != "" {
			return errors.New(
				"EIP-155 sweep policy must not set a reference; it is derived from the chain ID",
			)
		}
		return nil
	}
	if p.ChainID != 0 {
		return fmt.Errorf(
			"sweep policy for namespace %q must not carry an EIP-155 chain ID",
			profile.Namespace,
		)
	}
	if p.Reference == "" {
		return fmt.Errorf(
			"sweep policy for namespace %q requires a runtime reference",
			profile.Namespace,
		)
	}
	if !MatchesPOSIX(profile.ReferencePattern, p.Reference) {
		return fmt.Errorf(
			"sweep policy reference %q does not match namespace %q",
			p.Reference, profile.Namespace,
		)
	}
	return nil
}

func (p AssetPolicy) validate() error {
	if err := p.validateProtocol(); err != nil {
		return err
	}
	// Case rules come from the profile: a flat lowercase rule would refuse every base58 token key.
	if p.AssetKey == "" || p.AssetKey != strings.TrimSpace(p.AssetKey) ||
		len(p.AssetKey) > 255 {
		return errors.New("asset key must be canonical non-empty text")
	}
	profile, profileErr := ProfileFor(p.namespaceOrDefault())
	if profileErr != nil || !profile.CanonicalAssetKey(p.AssetKey) {
		return errors.New("asset key must be canonical for its chain family")
	}
	minimum, err := canonicalPolicyAmount(p.MinimumSweepAmount)
	if err != nil || minimum.IsZero() || minimum.Cmp(ledger.ExactAmount{}) < 0 {
		return errors.New("minimum sweep amount must be a positive canonical decimal")
	}
	retain, err := canonicalPolicyAmount(p.RetainAmount)
	if err != nil || retain.Cmp(ledger.ExactAmount{}) < 0 {
		return errors.New("retain amount must be a non-negative canonical decimal")
	}
	if p.ObservationMaxAge < MinimumObservationMaxAge ||
		p.ObservationMaxAge > MaximumObservationMaxAge {
		return fmt.Errorf(
			"observation maximum age must be between %s and %s",
			MinimumObservationMaxAge, MaximumObservationMaxAge,
		)
	}
	if p.ReferenceMaxBlockGap < MinimumReferenceMaxBlockGap ||
		p.ReferenceMaxBlockGap > MaximumReferenceMaxBlockGap {
		return fmt.Errorf(
			"reference maximum block gap must be between %d and %d",
			MinimumReferenceMaxBlockGap, MaximumReferenceMaxBlockGap,
		)
	}
	if p.ProviderQuoteMaxAge < MinimumProviderQuoteMaxAge ||
		p.ProviderQuoteMaxAge > MaximumProviderQuoteMaxAge {
		return fmt.Errorf(
			"provider quote maximum age must be between %s and %s",
			MinimumProviderQuoteMaxAge, MaximumProviderQuoteMaxAge,
		)
	}
	if p.ProviderQuoteMaxAge > p.ObservationMaxAge {
		return errors.New("provider quote maximum age must not exceed observation maximum age")
	}
	return nil
}

// What a lane binds every policy of its family with; in-flight work whose policy a person removed reads it here.
func FamilyFreshness(namespace string) AssetPolicy {
	gaps := map[string]int64{
		TronProfile.Namespace: TronReferenceMaxBlockGap, SolanaProfile.Namespace: SolanaReferenceMaxBlockGap,
		XRPLProfile.Namespace: XRPLReferenceMaxBlockGap,
	}
	return AssetPolicy{Namespace: namespace, ReferenceMaxBlockGap: gaps[namespace]}.normalized()
}

func canonicalPolicyAmount(raw string) (ledger.ExactAmount, error) {
	amount, err := ledger.ParseExactAmount(raw)
	if err != nil || amount.String() != raw {
		return ledger.ExactAmount{}, errors.New("amount is not canonical")
	}
	return amount, nil
}

// A policy amount in the asset's atomic units.
func PolicyAmountAtomic(raw string, decimals int) (*big.Int, error) {
	amount, err := canonicalPolicyAmount(raw)
	if err != nil || decimals < 0 || decimals > 255 {
		return nil, ErrPolicyUnavailable
	}
	atomic, err := amount.AtomicUnits(uint32(decimals))
	if err != nil || atomic.Sign() < 0 || atomic.BitLen() > 256 {
		return nil, ErrPolicyUnavailable
	}
	return atomic, nil
}

// Checked at policy validation, before any hold exists; TRC-10 is absent (needs its own encoder).
var sweepableStandards = map[models.AssetStandard]map[string]bool{
	models.AssetStandardNative: {
		EIP155Profile.Namespace: true,
		TronProfile.Namespace:   true,
		SolanaProfile.Namespace: true,
		XRPLProfile.Namespace:   true,
	},
	models.AssetStandardEVMERC20:  {EIP155Profile.Namespace: true},
	models.AssetStandardTronTRC20: {TronProfile.Namespace: true},
	models.AssetStandardSolanaSPL: {SolanaProfile.Namespace: true},
	// No Token-2022: transfer hooks and fees make the amount received differ from the amount sent.
}

// Per family, not a flat list: an ERC-20 policy on Tron would encode a call the chain cannot run.
func Sweepable(standard models.AssetStandard, namespace string) bool {
	return sweepableStandards[standard][namespace]
}

func SweepableStandards() []models.AssetStandard {
	names := make([]models.AssetStandard, 0, len(sweepableStandards))
	for standard := range sweepableStandards {
		names = append(names, standard)
	}
	sort.Slice(names, func(i, j int) bool { return names[i] < names[j] })
	return names
}

func TokenStandardFor(profile ProtocolProfile) models.AssetStandard {
	switch profile.Namespace {
	case TronProfile.Namespace:
		return models.AssetStandardTronTRC20
	case SolanaProfile.Namespace:
		return models.AssetStandardSolanaSPL
	default:
		return models.AssetStandardEVMERC20
	}
}

func (p AssetPolicy) validateAsset(standard models.AssetStandard, decimals *int) error {
	namespace := p.namespaceOrDefault()
	if !Sweepable(standard, namespace) {
		return fmt.Errorf(
			"sweep policy asset standard %q is not sweepable on namespace %q",
			standard, namespace,
		)
	}
	if decimals == nil || *decimals < 0 || *decimals > 255 {
		return errors.New("sweep policy asset requires bounded decimals")
	}
	minimum, _ := canonicalPolicyAmount(p.MinimumSweepAmount)
	retain, _ := canonicalPolicyAmount(p.RetainAmount)
	for _, value := range []struct {
		name   string
		amount ledger.ExactAmount
	}{
		{name: "minimum sweep amount", amount: minimum},
		{name: "retain amount", amount: retain},
	} {
		units, err := value.amount.AtomicUnits(uint32(*decimals))
		if err != nil {
			return fmt.Errorf("%s precision: %w", value.name, err)
		}
		if units.BitLen() > 256 {
			return fmt.Errorf("%s exceeds EVM uint256", value.name)
		}
	}
	return nil
}

func (p AssetPolicy) Digest() (string, error) {
	p = p.normalized()
	canonical := struct {
		SchemaVersion                  int    `json:"schema_version"`
		Namespace                      string `json:"namespace"`
		Reference                      string `json:"reference"`
		ChainID                        int64  `json:"chain_id"`
		AssetKey                       string `json:"asset_key"`
		MinimumSweepAmount             string `json:"minimum_sweep_amount"`
		RetainAmount                   string `json:"retain_amount"`
		ObservationMaxAgeNanoseconds   int64  `json:"observation_max_age_nanoseconds"`
		ReferenceMaxBlockGap           int64  `json:"reference_max_block_gap"`
		ProviderQuoteMaxAgeNanoseconds int64  `json:"provider_quote_max_age_nanoseconds"`
	}{
		SchemaVersion: sweepPolicySchemaVersion,
		Namespace:     p.namespaceOrDefault(), Reference: p.reference(),
		ChainID: p.ChainID, AssetKey: p.AssetKey,
		MinimumSweepAmount: p.MinimumSweepAmount, RetainAmount: p.RetainAmount,
		ObservationMaxAgeNanoseconds:   int64(p.ObservationMaxAge),
		ReferenceMaxBlockGap:           p.ReferenceMaxBlockGap,
		ProviderQuoteMaxAgeNanoseconds: int64(p.ProviderQuoteMaxAge),
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("encode EVM sweep policy: %w", err)
	}
	hash := sha256.Sum256(raw)
	return fmt.Sprintf("sha256:%x", hash), nil
}

// Never defaults the namespace: a caller that failed to read it would get an EVM policy for Tron.
func (set PolicySet) Resolve(
	namespace string,
	reference string,
	assetKey string,
	standard models.AssetStandard,
	decimals *int,
) (AssetPolicy, string, error) {
	if _, err := ProfileFor(namespace); err != nil {
		return AssetPolicy{}, "", err
	}
	policy, ok := set.entries[policyKey{
		namespace: namespace, reference: reference, assetKey: assetKey,
	}]
	if !ok {
		return AssetPolicy{}, "", ErrPolicyUnavailable
	}
	if err := policy.validateAsset(standard, decimals); err != nil {
		return AssetPolicy{}, "", fmt.Errorf("%w: %v", ErrPolicyUnavailable, err)
	}
	digest, err := policy.Digest()
	if err != nil {
		return AssetPolicy{}, "", err
	}
	return policy, digest, nil
}

// The set's policy for an asset as it holds it, unvalidated against the asset.
func (set PolicySet) Lookup(namespace, reference, assetKey string) (AssetPolicy, bool) {
	policy, ok := set.entries[policyKey{namespace: namespace, reference: reference, assetKey: assetKey}]
	return policy, ok
}

func (set PolicySet) Digests() ([]string, error) {
	digests := make([]string, 0, len(set.entries))
	for _, policy := range set.entries {
		digest, err := policy.Digest()
		if err != nil {
			return nil, err
		}
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	return digests, nil
}

// (namespace, reference, asset key) per policy, for a SQL row-value IN.
func (set PolicySet) KeyTuples() [][]any {
	tuples := make([][]any, 0, len(set.entries))
	for key := range set.entries {
		tuples = append(tuples, []any{key.namespace, key.reference, key.assetKey})
	}
	return tuples
}

func (set PolicySet) EIP155AssetKeys(chainID int64) []string {
	if chainID <= 0 {
		return nil
	}
	return set.AssetKeys(EIP155Profile.Namespace, strconv.FormatInt(chainID, 10))
}

func (set PolicySet) AssetKeys(namespace, reference string) []string {
	if namespace == "" || reference == "" {
		return nil
	}
	keys := make([]string, 0, len(set.entries))
	for key := range set.entries {
		if key.namespace == namespace && key.reference == reference {
			keys = append(keys, key.assetKey)
		}
	}
	sort.Strings(keys)
	return keys
}

// Mirrors the claim-time rules, where a failure silently skips the asset instead of refusing.
func ValidateEnteredPolicy(
	namespace string,
	standard models.AssetStandard,
	decimals *int,
	minimumSweepAmount string,
	retainAmount string,
) (string, string, error) {
	minimum, err := ledger.ParseExactAmount(strings.TrimSpace(minimumSweepAmount))
	if err != nil || minimum.IsZero() || minimum.Cmp(ledger.ExactAmount{}) < 0 {
		return "", "", errors.New("minimum sweep amount must be a positive decimal")
	}
	retain, err := ledger.ParseExactAmount(strings.TrimSpace(retainAmount))
	if err != nil || retain.Cmp(ledger.ExactAmount{}) < 0 {
		return "", "", errors.New("retain amount must be a non-negative decimal")
	}
	policy := AssetPolicy{
		Namespace:          namespace,
		MinimumSweepAmount: minimum.String(),
		RetainAmount:       retain.String(),
	}
	if _, err := ProfileFor(policy.namespaceOrDefault()); err != nil {
		return "", "", fmt.Errorf("sweep policies are not supported on %q: %w", namespace, err)
	}
	if err := policy.validateAsset(standard, decimals); err != nil {
		return "", "", err
	}
	if namespace == SolanaProfile.Namespace && standard == models.AssetStandardNative {
		floor, err := ledger.ExactAmountFromAtomic(big.NewInt(solanaoutbound.RentExemptMinimumLamports), 9)
		if err != nil || !retain.IsZero() && retain.Cmp(floor) < 0 {
			return "", "", fmt.Errorf("retain amount must be 0 or at least %s SOL, which covers the rent-exempt "+
				"minimum: the cluster refuses a sweep that leaves a deposit wallet below it, so the wallet would never "+
				"be swept", floor)
		}
	}
	return policy.MinimumSweepAmount, policy.RetainAmount, nil
}
