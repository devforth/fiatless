// Package sweeps holds what a sweep is worth and who writes it: the policies, each family's pricing and the node readers
// it prices from, and the planner that queues the sweep and gas top-up rows. SQL must never lower() a base58 address
// or cast runtime.reference to int (22P02 on Tron).
package sweeps

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/devforth/fiatless/application/backend/internal/withdrawaldestination"
)

var (
	ErrPolicyDrift       = errors.New("EVM sweep planning policy drift")
	ErrPolicyUnavailable = errors.New("EVM sweep deployment policy unavailable on this replica")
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

// The numeric reference is not an EIP-155 chain id: ChainIDFrom tells them apart by namespace, not shape.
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

var profiles = map[string]ProtocolProfile{
	EIP155Profile.Namespace: EIP155Profile,
	TronProfile.Namespace:   TronProfile,
	SolanaProfile.Namespace: SolanaProfile,
	XRPLProfile.Namespace:   XRPLProfile,
}

// Fails closed: a query scoped by an empty namespace would select every chain's rows.
func ProfileFor(namespace string) (ProtocolProfile, error) {
	profile, ok := profiles[namespace]
	if !ok {
		return ProtocolProfile{}, fmt.Errorf(
			"%w: sweep protocol namespace %q is not supported",
			ErrPolicyUnavailable, namespace,
		)
	}
	return profile, nil
}

func (profile ProtocolProfile) TokenAssetKey(contractAddress string) string {
	return profile.TokenAssetKeyPrefix + profile.ComparableAddress(contractAddress)
}

func (profile ProtocolProfile) CanonicalAssetKey(assetKey string) bool {
	if remainder, isToken := strings.CutPrefix(
		assetKey, profile.TokenAssetKeyPrefix,
	); isToken {
		return profile.CanonicalStoredAddress(remainder)
	}
	return assetKey == strings.ToLower(assetKey)
}

// Use on BOTH sides of any address predicate.
func (profile ProtocolProfile) AddressExpression(column string) string {
	if profile.FoldAddressCase {
		return "lower(" + column + ")"
	}
	return column
}

// Checked, not folded: a checksummed EVM address would lock correctly, then store the unfolded form.
func (profile ProtocolProfile) CanonicalStoredAddress(address string) bool {
	return address == profile.ComparableAddress(address) &&
		profile.ValidAddress(address) &&
		address != profile.BurnAddress
}

func (profile ProtocolProfile) SameAddress(left, right string) bool {
	return profile.ComparableAddress(left) == profile.ComparableAddress(right)
}

func (profile ProtocolProfile) ComparableAddress(address string) string {
	if profile.FoldAddressCase {
		return strings.ToLower(address)
	}
	return address
}

func (profile ProtocolProfile) ValidAddress(address string) bool {
	return MatchesPOSIX(profile.AddressPattern, address)
}

func (profile ProtocolProfile) ChainIDFrom(reference string) (int64, error) {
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

func (profile ProtocolProfile) ValidateChainCode(code, reference string) error {
	if !MatchesPOSIX(profile.ChainCodePattern, code) {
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
func MatchesPOSIX(pattern, value string) bool {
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
