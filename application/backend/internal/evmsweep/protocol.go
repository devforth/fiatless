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
	"fiatless/internal/withdrawaldestination"
)

type ProtocolProfile struct {
	Namespace        string
	ReferencePattern string
	AddressPattern   string
	// Must agree with the chain's canonical ingestion address mode.
	FoldAddressCase  bool
	CoinType         uint32
	BurnAddress      string
	ChainCodePattern string
	// Gates planning; a wrong stream joins no row and selects nothing, silently.
	CheckpointStream string
	// Must agree with internal/assets.
	TokenAssetKeyPrefix string
	// Solana: ingestion records the fee payer as sender, so never settle a leg against its source.
	FeePayerIsSeparate bool
}

func validReplayFenceForProfile(profile ProtocolProfile, chainID int64) bool {
	if profile.Namespace == EIP155Profile.Namespace {
		return chainID > 0
	}
	return chainID == 0
}

func (profile ProtocolProfile) tokenAssetKey(contractAddress string) string {
	return profile.TokenAssetKeyPrefix + profile.comparableAddress(contractAddress)
}

func (profile ProtocolProfile) canonicalAssetKey(assetKey string) bool {
	if remainder, isToken := strings.CutPrefix(
		assetKey, profile.TokenAssetKeyPrefix,
	); isToken {
		return profile.canonicalStoredAddress(remainder)
	}
	return assetKey == strings.ToLower(assetKey)
}

var EIP155Profile = ProtocolProfile{
	Namespace:           "eip155",
	ReferencePattern:    `^[1-9][0-9]*$`,
	AddressPattern:      `^0x[0-9a-f]{40}$`,
	FoldAddressCase:     true,
	CoinType:            60,
	BurnAddress:         "0x0000000000000000000000000000000000000000",
	ChainCodePattern:    `^(ethereum|bsc|evm-[1-9][0-9]*)$`,
	CheckpointStream:    "live:evm:canonical:v1",
	TokenAssetKeyPrefix: "evm:erc20:",
}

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

// Addresses start at 35 chars, not 32: no overlap with Tron's 34, and '1'-padded constants are refused.
var SolanaProfile = ProtocolProfile{
	Namespace:           "solana",
	ReferencePattern:    `^[1-9A-HJ-NP-Za-km-z]{32}$`,
	AddressPattern:      `^[1-9A-HJ-NP-Za-km-z]{35,44}$`,
	FoldAddressCase:     false,
	CoinType:            501,
	BurnAddress:         withdrawaldestination.SolanaIncinerator,
	ChainCodePattern:    `^(solana|solana-[a-z0-9-]+)$`,
	CheckpointStream:    "live:solana:canonical:v1",
	TokenAssetKeyPrefix: "solana:TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA:",
	FeePayerIsSeparate:  true,
}

func sweepableStandardNames() []models.AssetStandard {
	names := make([]models.AssetStandard, 0, len(sweepableStandards))
	for standard := range sweepableStandards {
		names = append(names, standard)
	}
	sort.Slice(names, func(i, j int) bool { return names[i] < names[j] })
	return names
}

func tokenStandardFor(profile ProtocolProfile) models.AssetStandard {
	switch profile.Namespace {
	case TronProfile.Namespace:
		return models.AssetStandardTronTRC20
	case SolanaProfile.Namespace:
		return models.AssetStandardSolanaSPL
	default:
		return models.AssetStandardEVMERC20
	}
}

// The numeric reference is not an EIP-155 chain id: chainIDFrom tells them apart by namespace, not shape.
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

// Fails closed: a query scoped by an empty namespace would select every chain's rows.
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

// Use on BOTH sides of any address predicate.
func (profile ProtocolProfile) addressExpression(column string) string {
	if profile.FoldAddressCase {
		return "lower(" + column + ")"
	}
	return column
}

// Checked, not folded: a checksummed EVM address would lock correctly, then store the unfolded form.
func (profile ProtocolProfile) canonicalStoredAddress(address string) bool {
	return address == profile.comparableAddress(address) &&
		profile.validAddress(address) &&
		address != profile.BurnAddress
}

func (profile ProtocolProfile) sameAddress(left, right string) bool {
	return profile.comparableAddress(left) == profile.comparableAddress(right)
}

func (profile ProtocolProfile) comparableAddress(address string) string {
	if profile.FoldAddressCase {
		return strings.ToLower(address)
	}
	return address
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

// Zero is stored as NULL: the column's CHECK is `> 0` and the pairing trigger keys on IS NULL.
func storedReplayFence(chainID int64) *int64 {
	if chainID == 0 {
		return nil
	}
	return &chainID
}

// By value: `left == right` on two *int64 compiles and compares addresses.
func sameOptionalFence(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// A deref-or-zero comparison would accept a NULL fence on an EVM row.
func sameReplayFence(stored *int64, derived int64) bool {
	if derived == 0 {
		return stored == nil
	}
	return stored != nil && *stored == derived
}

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

// Patterns are also bound into SQL as POSIX regexes: use only constructs RE2 and POSIX ERE agree on.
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

func (profile ProtocolProfile) validAddress(address string) bool {
	return matchesPOSIX(profile.AddressPattern, address)
}
