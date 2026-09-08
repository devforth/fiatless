// Package tokenmeta reads what a token contract says about itself, so an
// operator listing it types nothing the chain can contradict: decimals come
// from the contract, never from a listing site. It is chain-neutral; each
// runtime supplies a Describer over its own node connection.
package tokenmeta

import (
	"context"
	"errors"

	"fiatless/internal/models"
)

// Description is one token as its contract reports it.
type Description struct {
	// Standard is decided by the runtime that answered (Tron → tron_trc20).
	Standard models.AssetStandard
	// Contract is the normalised identity string admission will key.
	Contract string
	// TokenProgram is the program the token's mint belongs to, on the one
	// chain where a mint alone names no asset (Solana); "" elsewhere.
	TokenProgram string
	// Name and Symbol are best effort: "" when the contract does not answer.
	Name   string
	Symbol string
	// Decimals is required and comes from the token itself.
	Decimals int
}

// Describer answers for one network.
type Describer interface {
	Describe(ctx context.Context, contract string) (Description, error)
}

// ErrInvalidContract reports a malformed address for this chain.
var ErrInvalidContract = errors.New("invalid contract address for this chain")

// ErrNotAToken reports that no contract lives at the address, or that what
// lives there does not answer decimals().
var ErrNotAToken = errors.New("no token contract answers at this address")
