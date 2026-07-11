package models

import (
	"fiatless/pkg/blockchains/kernel"
	"fiatless/pkg/blockchains/tron/address"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type TronWalletBalance struct {
	TRXBalance         decimal.Decimal `json:"trx_balance"`
	AvailableEnergy    int64           `json:"available_energy"`
	TotalEnergy        int64           `json:"total_energy"`
	AvailableBandwidth int64           `json:"available_bandwidth"`
	TotalBandwidth     int64           `json:"total_bandwidth"`
	TRC20Balances      []TRC20Balance  `json:"trc20_balances"`
	TRC10Balances      []TRC10Balance  `json:"trc10_balances"`
}

type TRC20Balance struct {
	ContractAddress address.TronAddress `json:"contract_address"`
	Balance         decimal.Decimal     `json:"balance"`
}

type TRC10Balance struct {
	TokenID string          `json:"token_id"`
	Balance decimal.Decimal `json:"balance"`
}

type TronWalletBalanceRequest struct {
	Address          address.TronAddress   `json:"address"`
	IncludeTRX       bool                  `json:"includeTRX"`
	IncludeResources bool                  `json:"includeResources"`
	TRC20Tokens      []address.TronAddress `json:"trc20Tokens"`
	TRC10Tokens      []string              `json:"trc10Tokens"`
}

type TronWithdrawRequest struct {
	ContractAddress *address.TronAddress `json:"contractAddress,omitempty"`
	PrivateKey      string               `json:"privateKey"`
	ToAddress       address.TronAddress  `json:"toAddress"`
	Amount          decimal.Decimal      `json:"amount"`
	FeeLimit        int64                `json:"feeLimit"`
}

type TronWithdrawResponse struct {
	TransactionID string          `json:"transaction_id"`
	Fee           decimal.Decimal `json:"fee"` // in TRX
}

type TronParseBlocksToken struct {
	ID        uuid.UUID        `json:"id"`
	TokenID   *string          `json:"tokenId,omitempty"`
	TokenType kernel.TokenType `json:"tokenType"`
}

type TronParseBlocksRequest struct {
	LatestBlockNumber *uint64                `json:"latestBlockNumber,omitempty"`
	WalletAddresses   []address.TronAddress  `json:"walletAddresses"`
	Tokens            []TronParseBlocksToken `json:"tokens"`
}

type TronParseBlocksResponse struct {
	ParsedBlocksNumbers []uint64  `json:"parsedBlocksNumbers"`
	FailedBlocksNumbers []uint64  `json:"failedBlocksNumbers"`
	Deposits            []Deposit `json:"deposits"`
	LastBlockNumber     uint64    `json:"lastBlockNumber"`
}

type Deposit struct {
	TxID      string `json:"txid"`
	TokenID   string `json:"tokenId"`
	ToAddress string `json:"toAddress"`
	Amount    string `json:"amount"`
	Timestamp int64  `json:"timestamp"`
}
