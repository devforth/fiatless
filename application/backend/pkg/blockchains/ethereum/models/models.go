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

type EthereumWithdrawResponse struct {
	TransactionID string
}

type WalletTransaction struct {
	Address address.EthereumAddress
	Value   decimal.Decimal
	Token   *address.EthereumAddress
}

type Transaction struct {
	TxID         string
	From         address.EthereumAddress
	Fee          decimal.Decimal
	To           *address.EthereumAddress
	Transactions []WalletTransaction
}

// InternalTransaction is a provider-agnostic representation of an EVM internal
// transaction. It is populated by an InternalTransactionProvider (e.g. an
// Etherscan-compatible API or a local node trace).
type InternalTransaction struct {
	BlockNumber     string `json:"blockNumber"`
	TimeStamp       string `json:"timeStamp"`
	Hash            string `json:"hash"`
	From            string `json:"from"`
	To              string `json:"to"`
	Value           string `json:"value"`
	ContractAddress string `json:"contractAddress"`
	Input           string `json:"input"`
	Type            string `json:"type"`
	Gas             string `json:"gas"`
	GasUsed         string `json:"gasUsed"`
	TraceId         string `json:"traceId"`
	IsError         string `json:"isError"`
	ErrCode         string `json:"errCode"`
}
