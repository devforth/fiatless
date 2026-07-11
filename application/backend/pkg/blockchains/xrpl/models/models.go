package models

import (
	xrpl_address "github.com/Peersyst/xrpl-go/xrpl/transaction/types"
	"github.com/shopspring/decimal"
)

type XRPLWalletBalance struct {
	Balance string `json:"xrp_balance"`
}

type XRPLWalletBalanceRequest struct {
	Address xrpl_address.Address `json:"address"`
}

type XRPLWithdrawRequest struct {
	PrivateKey string               `json:"private_key"`
	ToAddress  xrpl_address.Address `json:"to_address"`
	Amount     decimal.Decimal      `json:"amount"`
}

type XRPLWithdrawResponse struct {
	TransactionID string `json:"transaction_id"`
}
