package models

import (
	"github.com/shopspring/decimal"
)

// Solana chain parameters. These are intrinsic properties of the chain, so they
// live with the Solana library rather than in the application's constants.
const (
	// SolanaDecimals is the number of decimals in SOL (1 SOL = 1e9 lamports).
	SolanaDecimals int = 9
)

type SolanaWalletBalance struct {
	SOLBalance decimal.Decimal `json:"sol_balance"`
}
