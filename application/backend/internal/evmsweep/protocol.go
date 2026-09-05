package evmsweep

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"fiatless/internal/models"
)

// ProtocolProfile is the chain-family shape every candidate-selection query in
// this package is scoped by. FoldAddressCase is the field to be careful with:
// lower() is a no-op on an EVM address and a silent no-match on base58check,
// where it yields a string no address can equal. The fold is a property of the
// chain, never a habit of the query author.
type ProtocolProfile struct {
	// Namespace is the chain_runtime_identities.namespace this profile selects.
	Namespace string
	// ReferencePattern is the POSIX regex a runtime reference must match.
	ReferencePattern string
	// AddressPattern is the POSIX regex a signing address must match, in the
	// canonical storage form for the chain.
	AddressPattern string
	// FoldAddressCase reports whether addresses compare case-insensitively. It
	// must agree with the chain's canonical ingestion mode
	// (canonical.AddressCaseInsensitive vs canonical.AddressExact).
	FoldAddressCase bool
	// CoinType is the SLIP-44 coin type the source signer derives with.
	CoinType uint32
	// BurnAddress is the chain's unspendable address; never a sweep source or
	// destination.
	BurnAddress string
	// ChainCodePattern is the POSIX regex a chains.code must match for this family.
	ChainCodePattern string
	// CheckpointStream is the canonical ingestion stream whose health gates
	// planning; a query on the wrong stream joins no row and selects nothing.
	CheckpointStream string
	// TokenAssetKeyPrefix is what a fungible-token asset key starts with on this
	// chain; must agree with internal/assets.
	TokenAssetKeyPrefix string
	// FeePayerIsSeparate is true on Solana only: a consolidation needs no funding
	// leg, and the sender canonical ingestion records is the FEE PAYER, so a leg
	// must not be settled against its source address.
	FeePayerIsSeparate bool
}

// validReplayFenceForProfile reports whether a derived chain id is right for
// this family: positive on EIP-155, exactly zero everywhere else.
func validReplayFenceForProfile(profile ProtocolProfile, chainID int64) bool {
	if profile.Namespace == EIP155Profile.Namespace {
		return chainID > 0
	}
	// Off EIP-155 a non-zero fence would be refused at INSERT by
	// assert_sweep_chain_identity_pairing, after a node round trip.
	return chainID == 0
}

// tokenAssetKey rebuilds the asset key for a contract address on this chain.
func (profile ProtocolProfile) tokenAssetKey(contractAddress string) string {
	return profile.TokenAssetKeyPrefix + profile.comparableAddress(contractAddress)
}

// canonicalAssetKey reports whether a deployment policy's asset key is
// well-formed for this family. A token key must carry a canonical address for
// this family after the prefix; base58 keys (TRC-20, SPL) are case-significant,
// so "is it lowercase" is wrong for them. Everything else must be lowercase.
func (profile ProtocolProfile) canonicalAssetKey(assetKey string) bool {
	if remainder, isToken := strings.CutPrefix(
		assetKey, profile.TokenAssetKeyPrefix,
	); isToken {
		return profile.canonicalStoredAddress(remainder)
	}
	return assetKey == strings.ToLower(assetKey)
}

// EIP155Profile is the EVM family: a positive decimal chain id, a 20-byte hex
// address, case-insensitive.
var EIP155Profile = ProtocolProfile{
	Namespace:        "eip155",
	ReferencePattern: `^[1-9][0-9]*$`,
	AddressPattern:   `^0x[0-9a-f]{40}$`,
	FoldAddressCase:  true,
	CoinType:         60,
	BurnAddress:      "0x0000000000000000000000000000000000000000",
	// The named chains plus the generic `evm-<chain id>` form; validateChainCode
	// cross-checks the numeric suffix against the runtime reference.
	ChainCodePattern:    `^(ethereum|bsc|evm-[1-9][0-9]*)$`,
	CheckpointStream:    "live:evm:canonical:v1",
	TokenAssetKeyPrefix: "evm:erc20:",
}

// TronProfile is Tron: a base58check address compared exactly. The reference
// is the CAIP-2 form (first four bytes of the genesis hash, e.g. 0x2b6653dc
// for mainnet), not the chain code.
var TronProfile = ProtocolProfile{
	Namespace:           "tron",
	ReferencePattern:    `^0x[0-9a-f]{8}$`,
	AddressPattern:      `^T[1-9A-HJ-NP-Za-km-z]{33}$`,
	FoldAddressCase:     false,
	CoinType:            195,
	BurnAddress:         "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb",
	ChainCodePattern:    `^(tron|tron-[a-z0-9-]+)$`,
	CheckpointStream:    "live:tron:canonical:v1",
	TokenAssetKeyPrefix: "tron:trc20:",
}

// SolanaProfile is Solana: a base58 pubkey compared exactly, with a fee payer
// named separately from the accounts a transaction acts on. The reference is
// the CAIP-2 form (first 32 characters of the genesis hash), not the chain code.
//
// The address band starts at 35, not the mathematical floor of 32, so it
// cannot overlap Tron's exactly-34; nothing stored here is shorter, and the
// '1'-padded system constants that are must be refused anyway. The burn
// address is the incinerator, which the length band alone would not refuse.
var SolanaProfile = ProtocolProfile{
	Namespace:           "solana",
	ReferencePattern:    `^[1-9A-HJ-NP-Za-km-z]{32}$`,
	AddressPattern:      `^[1-9A-HJ-NP-Za-km-z]{35,44}$`,
	FoldAddressCase:     false,
	CoinType:            501,
	BurnAddress:         "1nc1nerator11111111111111111111111111111111",
	ChainCodePattern:    `^(solana|solana-[a-z0-9-]+)$`,
	CheckpointStream:    "live:solana:canonical:v1",
	TokenAssetKeyPrefix: "solana:TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA:",
	FeePayerIsSeparate:  true,
}

// sweepableStandardNames is every standard any supported family can sweep, for
// queries that scan across families; the per-family pairing is asserted
// separately.
func sweepableStandardNames() []models.AssetStandard {
	names := make([]models.AssetStandard, 0, len(sweepableStandards))
	for standard := range sweepableStandards {
		names = append(names, standard)
	}
	sort.Slice(names, func(i, j int) bool { return names[i] < names[j] })
	return names
}

// tokenStandardFor is the family's fungible-token standard.
func tokenStandardFor(profile ProtocolProfile) models.AssetStandard {
	switch profile.Namespace {
	case TronProfile.Namespace:
		return models.AssetStandardTronTRC20
	case SolanaProfile.Namespace:
		// The original SPL Token Program only: Token-2022's transfer hooks and
		// fees mean a swept amount is not necessarily the amount that arrives.
		return models.AssetStandardSolanaSPL
	default:
		return models.AssetStandardEVMERC20
	}
}

// XRPLProfile is the XRP Ledger: a base58check AccountID compared exactly, on
// a network identified by its CAIP-2 ordinal (0, 1, 2 for Mainnet, Testnet,
// Devnet). That numeric reference is not an EIP-155 chain id; eip155_chain_id
// stays NULL, and chainIDFrom keeps the two apart by namespace, not shape.
//
// The length band (25..35) overlaps Solana's at 35; harmless, because the
// runtime identity decides the family, never an address match. The burn
// address is ACCOUNT_ZERO, which is inside the band and so must be named.
// TokenAssetKeyPrefix is 'xrpl:' so canonicalAssetKey refuses an issued
// currency's key: those are 'xrpl_decimal' with NULL decimals, unsweepable.
var XRPLProfile = ProtocolProfile{
	Namespace:           "xrpl",
	ReferencePattern:    `^(0|[1-9][0-9]*)$`,
	AddressPattern:      `^r[1-9A-HJ-NP-Za-km-z]{24,34}$`,
	FoldAddressCase:     false,
	CoinType:            144,
	BurnAddress:         "rrrrrrrrrrrrrrrrrrrrrhoLvTp",
	ChainCodePattern:    `^(xrpl|xrpl-[a-z0-9-]+)$`,
	CheckpointStream:    "live:xrpl:canonical:v1",
	TokenAssetKeyPrefix: "xrpl:",
}

var supportedProfiles = map[string]ProtocolProfile{
	EIP155Profile.Namespace: EIP155Profile,
	TronProfile.Namespace:   TronProfile,
	SolanaProfile.Namespace: SolanaProfile,
	XRPLProfile.Namespace:   XRPLProfile,
}

// profileFor resolves a namespace to its profile. It fails closed: an unknown
// namespace is an error rather than a silently unscoped query, because a query
// scoped by an empty namespace would select every chain's rows at once.
func profileFor(namespace string) (ProtocolProfile, error) {
	profile, ok := supportedProfiles[namespace]
	if !ok {
		return ProtocolProfile{}, fmt.Errorf(
			"%w: sweep protocol namespace %q is not supported",
			ErrPolicyUnavailable, namespace,
		)
	}
	return profile, nil
}

// addressExpression renders a SQL expression reading the column in this
// chain's comparison form. Use it on BOTH sides of any address predicate.
func (profile ProtocolProfile) addressExpression(column string) string {
	if profile.FoldAddressCase {
		return "lower(" + column + ")"
	}
	return column
}

// canonicalStoredAddress reports whether a value is an address of this chain
// in the exact form the ledger stores. Case is checked, not folded: folding
// would let a checksummed EVM address take the right lock and then write the
// unfolded form into its own rows.
func (profile ProtocolProfile) canonicalStoredAddress(address string) bool {
	return address == profile.comparableAddress(address) &&
		profile.validAddress(address) &&
		address != profile.BurnAddress
}

// sameAddress is address equality on this chain: case-insensitive on EVM,
// exact on base58check.
func (profile ProtocolProfile) sameAddress(left, right string) bool {
	return profile.comparableAddress(left) == profile.comparableAddress(right)
}

// comparableAddress renders a Go-side address into the same comparison form, so
// a bound parameter matches what addressExpression produces for its column.
func (profile ProtocolProfile) comparableAddress(address string) string {
	if profile.FoldAddressCase {
		return strings.ToLower(address)
	}
	return address
}

// reference is the runtime reference this policy's network is identified by.
// For EIP-155 it is derived from ChainID so the same fact is not held twice.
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

// validateProtocol is called from AssetPolicy.validate. It enforces that
// exactly one of the two identity fields is populated for the namespace.
func (p AssetPolicy) validateProtocol() error {
	profile, err := profileFor(p.namespaceOrDefault())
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
	if !matchesPOSIX(profile.ReferencePattern, p.Reference) {
		return fmt.Errorf(
			"sweep policy reference %q does not match namespace %q",
			p.Reference, profile.Namespace,
		)
	}
	return nil
}

// chainIDFrom derives the EIP-155 replay fence from a runtime reference; zero
// off EIP-155, which is what the schema stores there. A `reference::bigint`
// cast in SQL would raise 22P02 on a Tron reference instead.
func (profile ProtocolProfile) chainIDFrom(reference string) (int64, error) {
	if profile.Namespace != EIP155Profile.Namespace {
		return 0, nil
	}
	chainID, err := strconv.ParseInt(reference, 10, 64)
	if err != nil || chainID <= 0 {
		return 0, fmt.Errorf(
			"%w: EIP-155 runtime reference %q is not a positive chain id",
			ErrPolicyDrift, reference,
		)
	}
	return chainID, nil
}

// storedReplayFence renders a derived chain id for storage. Zero becomes NULL:
// eip155_chain_id is nullable but keeps its `> 0` CHECK, and
// assert_sweep_chain_identity_pairing keys on IS NULL.
func storedReplayFence(chainID int64) *int64 {
	if chainID == 0 {
		return nil
	}
	return &chainID
}

// sameOptionalFence compares two persisted fences by value; `left == right` on
// two *int64 compiles and compares addresses.
func sameOptionalFence(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// sameReplayFence is the read-side pairing rule: a derived zero must pair with
// a stored NULL, a derived non-zero with exactly that stored value. A
// deref-or-zero comparison would accept a NULL fence on an EVM row.
func sameReplayFence(stored *int64, derived int64) bool {
	if derived == 0 {
		return stored == nil
	}
	return stored != nil && *stored == derived
}

// validateChainCode checks a chains.code against the family; a generic
// `evm-<n>` code's suffix must equal the runtime reference.
func (profile ProtocolProfile) validateChainCode(code, reference string) error {
	if !matchesPOSIX(profile.ChainCodePattern, code) {
		return fmt.Errorf(
			"%w: chain code %q is not a %s network",
			ErrPolicyDrift, code, profile.Namespace,
		)
	}
	if profile.Namespace == EIP155Profile.Namespace &&
		len(code) > 4 && code[:4] == "evm-" && code[4:] != reference {
		return fmt.Errorf(
			"%w: chain code %q disagrees with runtime reference %q",
			ErrPolicyDrift, code, reference,
		)
	}
	return nil
}

var compiledPatterns sync.Map

// matchesPOSIX applies a profile pattern in Go. The same literal is bound into
// SQL as a POSIX regex, so patterns are restricted to constructs where RE2 and
// POSIX ERE agree: anchors, character classes, bounded repetition.
func matchesPOSIX(pattern, value string) bool {
	cached, ok := compiledPatterns.Load(pattern)
	if !ok {
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			return false
		}
		cached, _ = compiledPatterns.LoadOrStore(pattern, compiled)
	}
	return cached.(*regexp.Regexp).MatchString(value)
}

// validAddress reports whether an address is in this chain's canonical storage
// form; case is not folded first, because the stored form on a folding chain
// is lowercase.
func (profile ProtocolProfile) validAddress(address string) bool {
	return matchesPOSIX(profile.AddressPattern, address)
}
