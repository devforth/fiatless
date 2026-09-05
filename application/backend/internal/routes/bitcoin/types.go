package bitcoin

import (
	"github.com/shopspring/decimal"
)

type GetBalanceResponse struct {
	Balance *decimal.Decimal `json:"btc_balance,omitempty"`
}
