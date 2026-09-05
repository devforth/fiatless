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
	// Version 3 adds the protocol namespace and runtime reference. The digest
	// is written into every plan's fee_policy_digest and into the session
	// digest, so widening the canonical form MUST bump this: two policies that
	// differ only by namespace would otherwise hash identically and a Tron plan
	// could claim to have been planned under an EVM policy.
	sweepPolicySchemaVersion = 3

	// The freshness bounds a plan commits against: how stale a balance
	// observation and a fee quote may be, and how far the chain may have moved
	// past the position an observation was taken at. The defaults are the
	// policy-level values every family uses unless a policy entry overrides
	// them; the block gap is per family because it is counted in the canonical
	// scanner's own POSITION -- blocks on EVM and Tron (one every three seconds
	// there, so 20 is a minute), slots on Solana (allocated every ~400ms whether
	// or not the leader produces, so 150 is about a minute), ledger indexes on
	// XRPL (one every four seconds, so 30 is two minutes) -- all inside the
	// two-minute observation age.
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
// amounts are canonical display-unit strings and are included in the session
// digest. Execution fee caps remain owned by the EVM outbound policy.
type AssetPolicy struct {
	// Namespace is the chain family this policy applies to. Empty means
	// "eip155", which keeps every existing deployment's policy literal valid.
	Namespace string
	// ChainID is the EIP-155 chain id, and ONLY that. It is the replay fence
	// the signed bytes carry, not a general network identifier -- which is why
	// it must be zero outside the eip155 namespace rather than being
	// repurposed. Conflating the two is what assert_sweep_chain_identity_pairing
	// exists in the schema to prevent.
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
	// THE CASE RULE IS THE CHAIN'S, NOT THIS FUNCTION'S.
	//
	// It read `AssetKey != strings.ToLower(AssetKey)` — correct on EVM, where an
	// asset key is `evm:erc20:` plus a case-insensitively-compared contract
	// address, and false on every other family this package supports. A TRC-20
	// key is `tron:trc20:T…` and an SPL key is
	// `solana:Tokenkeg…:<mint>`; both embed a base58 value where case is
	// SIGNIFICANT, and the Solana prefix is mixed-case in its own right.
	//
	// So no token policy off EIP-155 could ever be constructed. The failure was
	// at PolicySet construction, i.e. at process start, naming "asset key" and
	// not the chain — and the consequence is not a wrong sweep but NO sweep: a
	// deployment configured for TRC-20 or SPL consolidation refuses to start, or,
	// if the operator lowercases the key to get past it, starts with a policy
	// whose key matches no chain_asset and a lane that claims nothing forever.
	//
	// Folding is now asked of the profile, which is the same source
	// addressExpression and comparableAddress use, so a policy key and the
	// ingestion key it must equal cannot disagree about case.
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

// sweepableStandards is the set of asset standards the sweep lane can build a
// transfer for. It is an allowlist rather than a denylist: a standard nobody has
// written a transfer encoder for must be refused at policy validation, not
// discovered at signing time when a hold is already active.
//
// TRC-10 is deliberately absent. It is not a contract call but a native
// protocol transfer with its own message type, so it needs its own encoder, and
// admitting it here before that exists would let a plan reach the signer with no
// way to serialize it.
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
	// models.AssetStandardXRPLIssued is DELIBERATELY absent, and it is a SCALE
	// problem before it is a policy one. Migration 92 requires every XRPL issued
	// asset to be amount_model 'xrpl_decimal' with decimals NULL -- an issued
	// balance carries up to 16 significant digits with its own exponent and has
	// no fixed scale -- while every selector in this package requires
	// amount_model 'atomic_integer' with decimals BETWEEN 0 AND 255, and
	// policyAmountAtomic converts through a scale that does not exist. So an
	// issued currency cannot become a sweep item at all, and admitting the
	// standard here would only move the refusal later, to a lane that claims
	// nothing while reporting success. See docs/V1-DEFINITION-OF-DONE.md, U7.
	//
	// models.AssetStandardSolanaToken2022 is DELIBERATELY absent. Token-2022
	// supports transfer hooks and a transfer fee, so the amount that arrives is
	// not necessarily the amount that was sent -- and a consolidation plan is
	// built from the amount it expects to move. Sweeping it would need the fee
	// configuration read from the mint and priced into the plan; refusing it by
	// omission is the honest answer until that exists, and it fails at policy
	// validation with the standard named rather than at settlement with a
	// shortfall nobody can attribute.
}

func (p AssetPolicy) validateAsset(standard models.AssetStandard, decimals *int) error {
	namespace := p.namespaceOrDefault()
	// Both directions matter. A TRC-20 policy on an EVM network would plan a
	// contract call against an address that is not a contract there, and an
	// ERC-20 policy on Tron would encode the wrong transfer entirely.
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

// resolve looks a policy up by the network's runtime identity.
//
// The namespace is required and never defaulted here, unlike on AssetPolicy: a
// caller that failed to read it would otherwise silently resolve an EVM policy
// for a Tron network and plan with the wrong minimum, retain amount, and fee
// model.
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
// chain, sorted, or nothing when the chain is not covered.
//
// Composition uses it to write chain_asset_states.sweep_enabled for exactly the
// assets the deployment asked for. Admitting a whole network instead would flip
// the gate on tokens with no policy: they could never be planned, so nothing
// would break visibly, but the database would advertise a capability the lane
// does not have.
func (set PolicySet) EIP155AssetKeys(chainID int64) []string {
	if chainID <= 0 {
		return nil
	}
	return set.AssetKeys(EIP155Profile.Namespace, strconv.FormatInt(chainID, 10))
}

// AssetKeys lists the asset keys this policy set admits on one network, sorted,
// or nothing when the network is not covered.
//
// This is the chain-neutral form of EIP155AssetKeys, and it exists because the
// guarantee that helper's comment describes was only ever enforced on EVM. The
// policy key has always been {namespace, reference, asset} — Tron, Solana and
// XRPL parse their per-asset policies with the same strict parser into the same
// map — so the restriction to eip155 was in the accessor, not in the model.
//
// The caller that matters is the composition-time check that every sweep_enabled
// asset is named by a policy. Without it a token can carry the capability while
// resolve() returns ErrPolicyUnavailable for it forever: the planner skips it in
// silence, the merchant API advertises consolidation for it, and the lane's own
// "is anything sweepable" guard is satisfied by some OTHER asset.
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
