package models

import (
	"fiatless/pkg/blockchains/bitcoin/address"

	"github.com/shopspring/decimal"
)

type BitcoinWalletBalance struct {
	Balance decimal.Decimal `json:"btc_balance"`
}

type BitcoinWalletBalanceRequest struct {
	Address address.BitcoinAddress `json:"address"`
}

type BitcoinWithdrawRequest struct {
	ToAddress address.BitcoinAddress `json:"to_address"`
	Amount    decimal.Decimal        `json:"amount"`
	UTXOs     []UTXO                 `json:"utxos"`
}

type UTXO struct {
	TransactionID     string          `json:"transaction_id"`
	Vout              int             `json:"vout"`
	PrivateKey        string          `json:"private_key"`
	Amount            decimal.Decimal `json:"amount"`
	ScriptPubKeyBytes []byte          `json:"script_pubkey_bytes"`
}

type BitcoinWithdrawResponse struct {
	TransactionID string          `json:"transaction_id"`
	Fee           decimal.Decimal `json:"fee"` // in BTC
}

type BitcoinParseBlocksRequest struct {
	LatestBlockNumber *uint64                  `json:"latestBlockNumber,omitempty"`
	WalletAddresses   []address.BitcoinAddress `json:"walletAddresses"`
	UTXOs             map[string]struct{}      `json:"utxos"`
}

type BitcoinParseBlocksResponse struct {
	ParsedBlocksNumbers []uint64             `json:"parsedBlocksNumbers"`
	FailedBlocksNumbers []uint64             `json:"failedBlocksNumbers"`
	Transactions        []BitcoinTransaction `json:"transactions"`
	LastBlockNumber     uint64               `json:"lastBlockNumber"`
}

type BitcoinTransaction struct {
	TxID string         `json:"txid"`
	Vin  []SpentUTXO    `json:"vin"`
	Vout []ReceivedUTXO `json:"vout"`
	Fee  float64        `json:"fee"`
	Time int64          `json:"time"`
}

type ReceivedUTXO struct {
	TxID            string `json:"txid"`
	Address         string `json:"address"`
	Amount          string `json:"amount"`
	Vout            int    `json:"vout"`
	Scriptpubkeyhex string `json:"scriptpubkeyhex"`
}

type SpentUTXO struct {
	TxID string `json:"txid"`
	Vout int    `json:"vout"`
}
