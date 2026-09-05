package solana

import (
	"github.com/shopspring/decimal"
)

type GetBalanceResponse struct {
	Balance *decimal.Decimal `json:"sol_balance,omitempty"`
}
