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
// this package is scoped by.
//
// Before this existed, nine queries carried `runtime.namespace = 'eip155' AND
// runtime.reference ~ '^[1-9][0-9]*$'` and `lower(signer.main_address) ~
// '^0x[0-9a-f]{40}$'` inline. Migrations 34, 35 and 36 made the sweep tables
// chain-neutral, so those literals were the only remaining reason a non-EVM
// network could not be swept -- and being literals, adding a chain by editing
// them one at a time is how one gets missed and silently selects nothing.
//
// FoldAddressCase is the field to be most careful with. An EVM address compares
// case-insensitively, so `lower()` on both sides of a money predicate is a
// no-op there. On a base58check chain `lower()` produces a string that is not a
// valid address and that no other arm can ever equal -- so a folded predicate
// does not merely fail to match, it silently matches NOTHING, and a mutex built
// on it silently stops mutexing. Two such bugs were already found in this
// codebase. The fold must therefore be a property of the chain, never a habit
// of the query author.
type ProtocolProfile struct {
	// Namespace is the chain_runtime_identities.namespace this profile selects.
	Namespace string
	// ReferencePattern is the POSIX regex a runtime reference must match. It is
	// part of the profile rather than assumed, because the reference's shape is
	// what a query relies on when it casts or concatenates it.
	ReferencePattern string
	// AddressPattern is the POSIX regex a signing address must match, in the
	// canonical storage form for the chain.
	AddressPattern string
	// FoldAddressCase reports whether addresses on this chain compare
	// case-insensitively. It must agree with the chain's canonical
	// ingestion mode -- canonical.AddressCaseInsensitive here,
	// canonical.AddressExact there -- or a sweep would look for a differently
	// cased spelling of an address than the one the ledger recorded.
	FoldAddressCase bool
	// CoinType is the SLIP-44 coin type the source signer derives with.
	CoinType uint32
	// BurnAddress is the chain's unspendable address. A sweep must never name it
	// as a source or a destination, and it is a per-chain constant rather than a
	// query literal for the same reason the shapes are.
	BurnAddress string
	// ChainCodePattern is the POSIX regex a `chains.code` must match for this
	// family. The candidate queries carried this as an inline allowlist, which
	// is a second place a new network has to be remembered.
	ChainCodePattern string
	// CheckpointStream is the canonical ingestion stream whose health gates
	// planning. Every candidate query joins the checkpoint to refuse planning
	// against a stale or halted scanner; a query left on the EVM stream would
	// join no row for a Tron network and select nothing -- or, worse, if a Tron
	// blockchain ever carried an EVM-named checkpoint, gate Tron planning on an
	// unrelated scanner's health.
	CheckpointStream string
	// TokenAssetKeyPrefix is what a fungible-token asset key starts with on this
	// chain, and must agree with internal/assets. The token planning and
	// observation paths re-derive the key from the contract address and compare
	// it to the stored one, which is a genuine cross-check that the row's key and
	// its contract have not drifted apart -- but as a hardcoded "evm:erc20:" it
	// refused every Tron asset, silently, as "no eligible item".
	TokenAssetKeyPrefix string
	// FeePayerIsSeparate reports whether this chain's transactions name a fee
	// payer independently of the accounts they act on.
	//
	// It is false on every account-model chain, where the address that signs is
	// the address that pays, and true on Solana. Two things follow from it and
	// nothing else in this package may assume either:
	//
	//   * a consolidation needs no funding leg, because the treasury can pay for
	//     a transfer the deposit wallet authorises in one atomic transaction; and
	//   * the sender canonical ingestion records is the FEE PAYER, so settling a
	//     leg against its source address compares the wrong two addresses. That
	//     failure is silent: it arrives as an ordinary settlement conflict, and a
	//     lane that never settles looks exactly like a lane with nothing to
	//     settle.
	FeePayerIsSeparate bool
}

// validReplayFenceForProfile reports whether a derived chain id is right for
// this family.
//
// It exists because `chainID <= 0` was the EVM way of saying "present and
// sane", and on Tron the correct value is exactly 0 -- so that test refused
// every Tron item. Inverting it per family in-line would be two conditions to
// keep in sync at each of the several call sites; this is one.
func validReplayFenceForProfile(profile ProtocolProfile, chainID int64) bool {
	if profile.Namespace == EIP155Profile.Namespace {
		return chainID > 0
	}
	// Off EIP-155 the fence must be absent, not merely different. A non-zero
	// value here would be written to eip155_chain_id, which
	// assert_sweep_chain_identity_pairing refuses -- but only at INSERT, after a
	// node round trip has already been spent.
	return chainID == 0
}

// tokenAssetKey rebuilds the asset key for a contract address on this chain.
//
// It exists so the comparison is written once. The EVM key folds its address to
// lowercase and the Tron key does not, which is exactly the distinction
// comparableAddress already owns.
func (profile ProtocolProfile) tokenAssetKey(contractAddress string) string {
	return profile.TokenAssetKeyPrefix + profile.comparableAddress(contractAddress)
}

// canonicalAssetKey reports whether a deployment policy's asset key is a
// well-formed key for this family.
//
// # Why this is not "is it lowercase"
//
// It was. `AssetKey != strings.ToLower(AssetKey)` is correct for `native`, for
// `trx`, and for an EVM key — `evm:erc20:` plus a case-insensitively-compared
// contract address — and it is FALSE for every token key off EIP-155. A TRC-20
// key is `tron:trc20:T…` and an SPL key is `solana:Tokenkeg…:<mint>`; both embed
// base58, where case is significant, and the Solana prefix is mixed-case in its
// own right. So no token policy off EIP-155 could ever be constructed: the
// failure landed at PolicySet construction, i.e. at process start, naming "asset
// key" rather than the chain.
//
// The consequence is not a wrong sweep, it is NO sweep — the deployment refuses
// to start, or the operator lowercases the key to get past it and the lane then
// matches no chain_asset and claims nothing forever.
//
// # It is STRICTER than the rule it replaces, not looser
//
// A key carrying this family's token prefix must carry a canonical address for
// this family after it, which the lowercase rule never checked. Everything else
// keeps the historic requirement, so `TRX` is still refused on Tron and an
// EIP-55 contract key is still refused on EVM.
func (profile ProtocolProfile) canonicalAssetKey(assetKey string) bool {
	if remainder, isToken := strings.CutPrefix(
		assetKey, profile.TokenAssetKeyPrefix,
	); isToken {
		return profile.canonicalStoredAddress(remainder)
	}
	return assetKey == lowerASCII(assetKey)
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
	// The named chains plus the generic `evm-<chain id>` form. The candidate
	// queries additionally required the numeric suffix to equal the runtime
	// reference; that cross-check is kept in Go, see validateChainCode.
	ChainCodePattern:    `^(ethereum|bsc|evm-[1-9][0-9]*)$`,
	CheckpointStream:    "live:evm:canonical:v1",
	TokenAssetKeyPrefix: "evm:erc20:",
}

// TronProfile is Tron: a base58check address compared exactly.
//
// The reference is Tron's CAIP-2 form -- the first four bytes of the genesis
// block hash, e.g. 0x2b6653dc for mainnet -- and NOT the chain code. The two
// look interchangeable and are not: chain codes are `tron` and `tron-nile`,
// references are hex. Confusing them yields a query that matches no network and
// therefore sweeps nothing, silently.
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
// named separately from the accounts a transaction acts on.
//
// The reference is Solana's CAIP-2 form -- the first 32 characters of the
// cluster's genesis hash, per CAIP-30 -- and NOT the chain code, exactly as on
// Tron. Both are base58 and they look interchangeable; a query given the wrong
// one matches no network and sweeps nothing, silently.
//
// THE ADDRESS BAND STARTS AT 35, NOT 32. A 32-byte value base58-encodes to
// 32..44 characters, so 32 is the mathematical floor, and it is the wrong one
// here: it overlaps Tron's exactly-34, which would make "a malformed Tron
// address" and "a Solana address" indistinguishable to every shape check in the
// schema. Nothing this system stores is shorter than 35 anyway -- that needs a
// pubkey's top 57 bits to be zero -- and the values that ARE shorter are the
// '1'-padded system constants this lane must refuse regardless. The same literal
// is what migration 86 puts in the database.
//
// The burn address is the incinerator rather than the all-zero pubkey. Both are
// refused, but only one of them is refused by something other than the length
// band, and BurnAddress holds exactly one value.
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
// the queries that scan across families and cannot narrow to one. It is a
// superset check only: the per-family pairing is asserted separately, so a
// TRC-20 asset passing this list is still refused on an EVM network.
func sweepableStandardNames() []models.AssetStandard {
	names := make([]models.AssetStandard, 0, len(sweepableStandards))
	for standard := range sweepableStandards {
		names = append(names, standard)
	}
	sort.Slice(names, func(i, j int) bool { return names[i] < names[j] })
	return names
}

// tokenStandardFor is the family's fungible-token standard: the one a
// non-native sweep plan must carry. A single fixed constant here was safe only
// while one family existed.
func tokenStandardFor(profile ProtocolProfile) models.AssetStandard {
	switch profile.Namespace {
	case TronProfile.Namespace:
		return models.AssetStandardTronTRC20
	case SolanaProfile.Namespace:
		// The ORIGINAL SPL Token Program only. Token-2022 is a different program
		// with a different asset key, and its transfer hooks and transfer fees
		// mean a swept amount is not necessarily the amount that arrives -- so it
		// is deliberately not sweepable rather than swept on an assumption. See
		// sweepableStandards, which refuses it by name.
		return models.AssetStandardSolanaSPL
	default:
		return models.AssetStandardEVMERC20
	}
}

// XRPLProfile is the XRP Ledger: a base58check AccountID compared exactly, on a
// network identified by an ORDINAL.
//
// # The reference is a small integer, and that is not a mistake
//
// Tron's CAIP-2 reference is a genesis-hash prefix and Solana's is a truncated
// genesis hash, so a numeric reference here looks like an EIP-155 chain id that
// escaped into the wrong namespace. It is not: XRPL's CAIP-2 references are 0,
// 1 and 2 for Mainnet, Testnet and Devnet, which is what
// internal/chainsync/xrpl/runtime stores and what server_info's network_id
// reports. The value must still be zero in eip155_chain_id -- ChainID and
// Reference are different facts, and chainIDFrom keeps them apart by namespace
// rather than by shape.
//
// # THE LENGTH BAND OVERLAPS SOLANA'S AT 35, DELIBERATELY
//
// An XRPL classic address is 'r' plus 24 to 34 base58 characters, so 25 to 35
// in total, and 33 to 35 is the common case. Solana's band starts at 35
// precisely to avoid overlapping Tron's exactly-34; it cannot also avoid XRPL,
// and narrowing this band to dodge it would refuse real accounts. The overlap is
// harmless because nothing decides a family by matching an address: the network's
// runtime identity does, and every predicate is built from ONE resolved profile.
// Migration 102 says the same thing from the schema's side.
//
// Ripple's base58 alphabet is a PERMUTATION of Bitcoin's, not a different
// character set, so the class here is identical to Tron's and Solana's -- which
// is why migration 93's withdrawal-side tables already use it.
//
// The burn address is ACCOUNT_ZERO, the encoding of twenty zero bytes: what an
// uninitialised AccountID serialises to, and what the protocol itself means by
// "no account". Unlike Solana's all-zero pubkey it is INSIDE the length band at
// 27 characters, so naming it is the only thing that keeps it off a money path.
// ACCOUNT_ONE is excluded by migration 102's CHECKs, where an address has to
// survive being written down; BurnAddress holds exactly one value.
//
// TokenAssetKeyPrefix is 'xrpl:' so that canonicalAssetKey routes an issued
// currency's key -- 'xrpl:<currency>:<issuer>' -- into the address branch and
// refuses it. That is the truthful answer today: sweepableStandards admits only
// 'native' here, because an XRPL issued currency is amount_model 'xrpl_decimal'
// with NULL decimals (migration 92 enforces exactly that) while every sweep
// selector in this package requires 'atomic_integer' with bounded decimals. An
// issued currency cannot be enrolled as a sweep item at all, so a policy naming
// one must fail at construction rather than start a lane that claims nothing.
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

// addressExpression renders a SQL expression that reads the given column in the
// comparison form this chain uses. Callers must use it on BOTH sides of any
// address predicate -- comparing a folded column against an unfolded literal is
// the same silent no-match as folding a base58 address.
func (profile ProtocolProfile) addressExpression(column string) string {
	if profile.FoldAddressCase {
		return "lower(" + column + ")"
	}
	return column
}

// canonicalStoredAddress reports whether a value is an address of this chain in
// the exact form the ledger stores.
//
// It replaces a cluster of EVM-shaped assertions that appeared at each item-lock
// site: `value == strings.ToLower(value)`, `len(value) == 42`,
// `common.IsHexAddress(value)`, and a zero-address exclusion. Every one of those
// refuses a Tron address — the case check first, since base58check is mixed-case
// by construction — so a Tron item could not be locked at all.
//
// The case requirement is kept rather than folded here, and on purpose: folding
// silently would let a caller pass a checksummed EVM address, take the right
// lock, and then write the unfolded form into its own rows, where the mismatch
// surfaces much later as a row that matches no lane.
func (profile ProtocolProfile) canonicalStoredAddress(address string) bool {
	return address == profile.comparableAddress(address) &&
		profile.validAddress(address) &&
		address != profile.BurnAddress
}

// sameAddress is address equality on this chain. On EVM it is case-insensitive;
// on base58check it is exact, because there two addresses differing only in case
// are two different addresses and folding them together would make a custody
// check pass on a mismatch.
func (profile ProtocolProfile) sameAddress(left, right string) bool {
	return profile.comparableAddress(left) == profile.comparableAddress(right)
}

// comparableAddress renders a Go-side address into the same comparison form, so
// a bound parameter matches what addressExpression produces for its column.
func (profile ProtocolProfile) comparableAddress(address string) string {
	if profile.FoldAddressCase {
		return lowerASCII(address)
	}
	return address
}

// lowerASCII folds only ASCII letters. strings.ToLower applies Unicode case
// folding, which can change a string's byte length -- on an address that would
// silently produce a value of the wrong length that the shape regex then
// rejects for a reason unrelated to the real fault.
func lowerASCII(value string) string {
	folded := []byte(value)
	for index, character := range folded {
		if character >= 'A' && character <= 'Z' {
			folded[index] = character + ('a' - 'A')
		}
	}
	return string(folded)
}

// reference is the runtime reference this policy's network is identified by.
//
// For EIP-155 it is derived from ChainID rather than stored separately: the
// chain id IS the reference there, and holding the same fact twice is how the
// two drift apart. For every other namespace ChainID is not applicable and must
// be zero -- the same "not applicable is zero, never absent" rule the schema
// uses for fee columns, for the same reason.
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

// chainIDFrom derives the EIP-155 replay fence from a runtime reference.
//
// It returns 0 for every other namespace, which is the value the schema stores
// in eip155_chain_id there -- migration 34 made that column nullable and added
// assert_sweep_chain_identity_pairing so the two can never disagree. The reason
// this is a function rather than a `reference::bigint` cast in SQL is that the
// cast raises 22P02 on a non-numeric reference: a Tron network reaching an
// EVM-shaped query would abort the transaction with a malformed-input error
// naming neither the chain nor the query.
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

// storedReplayFence renders a derived EIP-155 chain id for storage.
//
// Zero becomes NULL, and that is not a convenience: migration 34 dropped
// NOT NULL from eip155_chain_id but KEPT its `> 0` CHECK, so NULL is legal and
// zero is not. Writing the zero this package uses to mean "no fence" straight
// into the column would be refused by the CHECK -- and if the CHECK were ever
// relaxed, it would be worse, because assert_sweep_chain_identity_pairing keys on
// IS NULL and a zero would satisfy neither branch cleanly.
func storedReplayFence(chainID int64) *int64 {
	if chainID == 0 {
		return nil
	}
	return &chainID
}

// sameOptionalFence compares two persisted fences BY VALUE.
//
// This exists because `left == right` on two *int64 is legal Go that compares
// ADDRESSES, so the compiler cannot flag it -- and the read-back equality checks
// that guard every plan insert did exactly that the moment the column became
// nullable. Two distinct pointers to the same chain id compared unequal, so every
// plan insert reported "conflicts with persisted evidence" and 47 tests failed at
// once. A quieter version of the same mistake, in a path with no read-back check,
// would have compared unequal forever without any error.
func sameOptionalFence(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// sameReplayFence compares a persisted fence against a derived chain id.
//
// It is the single place the pairing rule lives on the read side: a derived zero
// means the family has no fence and MUST pair with a stored NULL, and a derived
// non-zero must pair with exactly that stored value. Written inline as
// `stored != derived` this comparison is a type error; written as
// `*stored != derived` it panics off EIP-155; written as
// `deref-or-zero != derived` it silently accepts a NULL fence on an EVM row,
// which would let a plan reach the signer with no cross-chain replay
// commitment.
func sameReplayFence(stored *int64, derived int64) bool {
	if derived == 0 {
		return stored == nil
	}
	return stored != nil && *stored == derived
}

// validateChainCode checks a chains.code against the family, including the
// cross-check the candidate queries carried inline: a generic `evm-<n>` code's
// numeric suffix must equal the runtime reference, so a network cannot claim one
// chain id in its code and another in its runtime identity.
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
// SQL as a POSIX regex, which is deliberate: holding the shape once means a Go
// validator and a database predicate cannot disagree about what an address or a
// reference looks like. The patterns are restricted to constructs where RE2 and
// POSIX ERE agree -- anchors, character classes, and bounded repetition -- so
// one literal is safe to use in both engines.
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
// form. It is deliberately strict about case rather than folding first: on a
// case-insensitive chain the canonical stored form is lowercase, so a mixed-case
// value reaching a query would compare unequal to the stored row.
func (profile ProtocolProfile) validAddress(address string) bool {
	return matchesPOSIX(profile.AddressPattern, address)
}
