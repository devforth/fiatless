// Package tokenmeta reads token metadata from the contract itself; decimals never come from a listing site.
package tokenmeta

import (
	"context"
	"errors"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

type Description struct {
	Standard models.AssetStandard
	Contract string
	// Solana only, where a mint alone names no asset; "" elsewhere.
	TokenProgram string
	Name         string
	Symbol       string
	Decimals     int
}

type Describer interface {
	Describe(ctx context.Context, contract string) (Description, error)
}

var ErrInvalidContract = errors.New("invalid contract address for this chain")

var ErrNotAToken = errors.New("no token contract answers at this address")
