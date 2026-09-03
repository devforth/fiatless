package models

import (
	"fiatless/pkg/blockchains/ethereum/utils/address"

	"github.com/shopspring/decimal"
)

type EthereumWalletBalance struct {
	ETHBalance    decimal.Decimal
	ERC20Balances []ERC20Balance
}

type ERC20Balance struct {
	ContractAddress address.EthereumAddress
	Balance         decimal.Decimal
}
