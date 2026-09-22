package evmsweep

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
)

const (
	// sweepPolicySchemaVersion is hashed into every plan's fee_policy_digest and
	// the session digest, so widening the canonical form must bump it.
	sweepPolicySchemaVersion = 3

	// The freshness bounds a plan commits against. The block gap is per family
	// because it is counted in the scanner's own position: blocks on EVM and
	// Tron (~3s), slots on Solana (~400ms), ledger indexes on XRPL (~4s), each
	// about a minute inside the two-minute observation age.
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

// AssetPolicy is the deployment-owned, asset-specific planning policy. Exact
// amounts are canonical display-unit strings and are part of the session digest.
type AssetPolicy struct {
	// Namespace is the chain family this policy applies to; empty means "eip155".
	Namespace string
	// ChainID is the EIP-155 replay fence the signed bytes carry, not a general
	// network id; it must be zero off eip155 (assert_sweep_chain_identity_pairing).
	ChainID int64
	// Reference is the runtime reference for a non-EIP-155 namespace. It must be
	// empty for eip155, where the reference is derived from ChainID.
	Reference            string
	AssetKey             string
	MinimumSweepAmount   string
	RetainAmount         string
	ObservationMaxAge    time.Duration
	ReferenceMaxBlockGap int64
	ProviderQuoteMaxAge  time.Duration
}

// policyKey is keyed by (namespace, reference) rather than by chain id, because
// a Tron network has no chain id and every namespace numbers its own networks.
type policyKey struct {
	namespace string
	reference string
	assetKey  string
}

// PolicySet is an immutable copy of the deployment policy. Its zero value is a
// safe disabled set: no session can be queued or claimed.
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

func (p AssetPolicy) validate() error {
	if err := p.validateProtocol(); err != nil {
		return err
	}
	// Case folding is asked of the profile: an EVM asset key embeds a
	// case-insensitive contract address, a TRC-20 or SPL key embeds
	// case-significant base58, so a flat lowercase rule would refuse every token
	// policy off EIP-155 at process start.
	if p.AssetKey == "" || p.AssetKey != strings.TrimSpace(p.AssetKey) ||
		len(p.AssetKey) > 255 {
		return errors.New("asset key must be canonical non-empty text")
	}
	profile, profileErr := profileFor(p.namespaceOrDefault())
	if profileErr != nil || !profile.canonicalAssetKey(p.AssetKey) {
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

func canonicalPolicyAmount(raw string) (ledger.ExactAmount, error) {
	amount, err := ledger.ParseExactAmount(raw)
	if err != nil || amount.String() != raw {
		return ledger.ExactAmount{}, errors.New("amount is not canonical")
	}
	return amount, nil
}

// sweepableStandards is the allowlist of standards the lane can build a
// transfer for; a standard with no encoder is refused at policy validation, not
// at signing with a hold already active. TRC-10 is absent: it is a native
// protocol transfer with its own message type and needs its own encoder.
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
	// XRPL issued assets are absent: they are amount_model 'xrpl_decimal' with
	// decimals NULL, and every selector here requires 'atomic_integer' with
	// bounded decimals, so one cannot become a sweep item at all.
	// Solana Token-2022 is absent: transfer hooks and transfer fees mean the
	// amount that arrives is not the amount sent, and a plan is built from the
	// amount it expects to move.
}

func (p AssetPolicy) validateAsset(standard models.AssetStandard, decimals *int) error {
	namespace := p.namespaceOrDefault()
	// Both directions matter: a TRC-20 policy on EVM plans a call against a
	// non-contract, an ERC-20 policy on Tron encodes the wrong transfer.
	if !sweepableStandards[standard][namespace] {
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

func (p AssetPolicy) digest() (string, error) {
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

// resolve looks a policy up by the network's runtime identity. The namespace is
// never defaulted here: a caller that failed to read it would resolve an EVM
// policy for a Tron network.
func (set PolicySet) resolve(
	namespace string,
	reference string,
	assetKey string,
	standard models.AssetStandard,
	decimals *int,
) (AssetPolicy, string, error) {
	if _, err := profileFor(namespace); err != nil {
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
	digest, err := policy.digest()
	if err != nil {
		return AssetPolicy{}, "", err
	}
	return policy, digest, nil
}

func (set PolicySet) digests() ([]string, error) {
	digests := make([]string, 0, len(set.entries))
	for _, policy := range set.entries {
		digest, err := policy.digest()
		if err != nil {
			return nil, err
		}
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	return digests, nil
}

// EIP155AssetKeys lists the asset keys this policy set admits on one EIP-155
// chain, sorted, or nothing when the chain is not covered. Composition uses it
// to set chain_asset_states.sweep_enabled for exactly the assets with a policy.
func (set PolicySet) EIP155AssetKeys(chainID int64) []string {
	if chainID <= 0 {
		return nil
	}
	return set.AssetKeys(EIP155Profile.Namespace, strconv.FormatInt(chainID, 10))
}

// AssetKeys is the chain-neutral form of EIP155AssetKeys. Composition checks
// that every sweep_enabled asset is named by a policy; without that a token can
// carry the capability while resolve() refuses it forever and the planner skips
// it in silence.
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

// ValidateEnteredPolicy applies at entry the rules the lane otherwise checks
// only at claim time, where a failure silently skips the asset. It returns
// the amounts in canonical form.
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
	if _, err := profileFor(policy.namespaceOrDefault()); err != nil {
		return "", "", fmt.Errorf("sweep policies are not supported on %q: %w", namespace, err)
	}
	if err := policy.validateAsset(standard, decimals); err != nil {
		return "", "", err
	}
	return policy.MinimumSweepAmount, policy.RetainAmount, nil
}
