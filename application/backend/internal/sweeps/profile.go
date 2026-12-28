// Package sweeps holds what a sweep is worth and who writes it: the policies, each family's pricing and the node readers
// it prices from, and the planner that queues the sweep and gas top-up rows. SQL must never lower() a base58 address
// or cast runtime.reference to int (22P02 on Tron).
package sweeps

import (
	"errors"
	"fmt"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/withdrawaldestination"
)

var ErrPolicyUnavailable = errors.New("EVM sweep deployment policy unavailable on this replica")

type ProtocolProfile struct {
	Namespace string
	// Must agree with the chain's canonical ingestion address mode.
	FoldAddressCase bool
	BurnAddress     string
	// Gates planning; a wrong stream joins no row and selects nothing, silently.
	CheckpointStream string
	// A token's transfer burns the source's own coin; elsewhere the treasury pays, or there are no tokens.
	SourcePaysTokenFee bool
}

var EIP155Profile = ProtocolProfile{
	Namespace:          "eip155",
	FoldAddressCase:    true,
	BurnAddress:        "0x0000000000000000000000000000000000000000",
	CheckpointStream:   "live:evm:canonical:v1",
	SourcePaysTokenFee: true,
}

var TronProfile = ProtocolProfile{
	Namespace:          "tron",
	FoldAddressCase:    false,
	BurnAddress:        "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb",
	CheckpointStream:   "live:tron:canonical:v1",
	SourcePaysTokenFee: true,
}

var SolanaProfile = ProtocolProfile{
	Namespace:        "solana",
	FoldAddressCase:  false,
	BurnAddress:      withdrawaldestination.SolanaIncinerator,
	CheckpointStream: "live:solana:canonical:v1",
}

var XRPLProfile = ProtocolProfile{
	Namespace:        "xrpl",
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

func (profile ProtocolProfile) SameAddress(left, right string) bool {
	return profile.ComparableAddress(left) == profile.ComparableAddress(right)
}

func (profile ProtocolProfile) ComparableAddress(address string) string {
	if profile.FoldAddressCase {
		return strings.ToLower(address)
	}
	return address
}
