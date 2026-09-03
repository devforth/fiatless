package models

import (
	"github.com/shopspring/decimal"
)

type BitcoinWalletBalance struct {
	Balance decimal.Decimal `json:"btc_balance"`
}
