package bitcoin

import (
	"github.com/shopspring/decimal"
)

type GetBalanceRequest struct {
	Address string `in:"path=address"`
}

type GetBalanceResponse struct {
	Balance *decimal.Decimal `json:"btc_balance,omitempty"`
}
