package models

import (
	"github.com/shopspring/decimal"
)

const (
	SolanaDecimals int = 9
)

type SolanaWalletBalance struct {
	SOLBalance decimal.Decimal `json:"sol_balance"`
}
