package models

import (
	"fiatless/pkg/blockchains/solana/address"

	"github.com/shopspring/decimal"
)

// Solana chain parameters. These are intrinsic properties of the chain, so they
// live with the Solana library rather than in the application's constants.
const (
	// SolanaLimitTransactions is the page size getSignaturesForAddress returns.
	SolanaLimitTransactions int = 1000
	// SolanaDecimals is the number of decimals in SOL (1 SOL = 1e9 lamports).
	SolanaDecimals int = 9
)

type SolanaWalletBalance struct {
	SOLBalance decimal.Decimal `json:"sol_balance"`
}

type SolanaWalletBalanceRequest struct {
	Address address.SolanaAddress `json:"address"`
}

type SolanaWithdrawRequest struct {
	ExpandedPrivateKey string                `json:"expanded_private_key"` // seed (32 bytes) + 32 bytes of public key
	ToAddress          address.SolanaAddress `json:"to_address"`
	Amount             decimal.Decimal       `json:"amount"`
}

type SolanaWithdrawResponse struct {
	TransactionID string `json:"transaction_id"`
}

type SolanaGetWalletTransactionsRequest struct {
	WalletAddress       address.SolanaAddress `json:"walletAddress"`
	LatestTransactionId *string               `json:"latestTransactionId,omitempty"`
}

type SolanaGetWalletTransactionsResponse struct {
	Transactions []SolanaTransaction `json:"transactions"`
}

type SolanaTransaction struct {
	TxID      string          `json:"txid"`
	Address   string          `json:"address"`
	Fee       decimal.Decimal `json:"fee"`
	Amount    decimal.Decimal `json:"amount"`
	Timestamp int64           `json:"timestamp"`
}

type SolanaParseBlocksRequest struct {
	LatestBlockNumber *uint64                 `json:"latestBlockNumber,omitempty"`
	WalletAddresses   []address.SolanaAddress `json:"walletAddresses"`
	TokenID           string                  `json:"tokenId"`
}

type SolanaDeposit struct {
	TxID      string `json:"txid"`
	TokenID   string `json:"tokenId"`
	ToAddress string `json:"toAddress"`
	Amount    string `json:"amount"` // decimal string
	Timestamp int64  `json:"timestamp"`
}

type SolanaParseBlocksResponse struct {
	Deposits        []SolanaDeposit `json:"deposits"`
	LastBlockNumber uint64          `json:"lastBlockNumber"`
}
