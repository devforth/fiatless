// Package sweeps holds what a sweep is worth and who writes it: the policies, each family's pricing and the node readers
// it prices from, and the planner that queues the sweep and gas top-up rows. SQL must never lower() a base58 address
// or cast runtime.reference to int (22P02 on Tron).
package sweeps

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/devforth/fiatless/application/backend/internal/withdrawaldestination"
)

var ErrPolicyUnavailable = errors.New("EVM sweep deployment policy unavailable on this replica")

type ProtocolProfile struct {
	Namespace      string
	AddressPattern string
	// Must agree with the chain's canonical ingestion address mode.
	FoldAddressCase bool
	BurnAddress     string
	// Gates planning; a wrong stream joins no row and selects nothing, silently.
	CheckpointStream string
}

var EIP155Profile = ProtocolProfile{
	Namespace:        "eip155",
	AddressPattern:   `^0x[0-9a-f]{40}$`,
	FoldAddressCase:  true,
	BurnAddress:      "0x0000000000000000000000000000000000000000",
	CheckpointStream: "live:evm:canonical:v1",
}

var TronProfile = ProtocolProfile{
	Namespace:        "tron",
	AddressPattern:   `^T[1-9A-HJ-NP-Za-km-z]{33}$`,
	FoldAddressCase:  false,
	BurnAddress:      "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb",
	CheckpointStream: "live:tron:canonical:v1",
}

// Addresses start at 35 chars, not 32: no overlap with Tron's 34, and '1'-padded constants are refused.
var SolanaProfile = ProtocolProfile{
	Namespace:        "solana",
	AddressPattern:   `^[1-9A-HJ-NP-Za-km-z]{35,44}$`,
	FoldAddressCase:  false,
	BurnAddress:      withdrawaldestination.SolanaIncinerator,
	CheckpointStream: "live:solana:canonical:v1",
}

var XRPLProfile = ProtocolProfile{
	Namespace:        "xrpl",
	AddressPattern:   `^r[1-9A-HJ-NP-Za-km-z]{24,34}$`,
	FoldAddressCase:  false,
	BurnAddress:      "rrrrrrrrrrrrrrrrrrrrrhoLvTp",
	CheckpointStream: "live:xrpl:canonical:v1",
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
