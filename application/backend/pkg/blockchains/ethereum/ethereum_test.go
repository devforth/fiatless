package ethereum

import (
	"math/big"
	"testing"

	"fiatless/pkg/blockchains/ethereum/utils/address"
	"fiatless/pkg/utils/set"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/shopspring/decimal"
)

func TestParseLogsUsesTokenDecimals(t *testing.T) {
	client := &EthClient{}
	token := common.HexToAddress("0x0000000000000000000000000000000000000010")
	from := common.HexToAddress("0x0000000000000000000000000000000000000020")
	to := common.HexToAddress("0x0000000000000000000000000000000000000030")
	txHash := common.HexToHash("0xabcd")

	wallets := set.NewSet[address.EthereumAddress]()
	wallets.Add(to)
	tokens := set.NewSet[address.EthereumAddress]()
	tokens.Add(token)

	logs := []types.Log{
		{
			Address: token,
			Topics: []common.Hash{
				TransferSignature,
				common.BytesToHash(from.Bytes()),
				common.BytesToHash(to.Bytes()),
			},
			Data:   common.LeftPadBytes(big.NewInt(1234567).Bytes(), 32),
			TxHash: txHash,
		},
	}

	parsed, err := client.parseLogs(logs, wallets, tokens, map[address.EthereumAddress]int{token: 6})
	if err != nil {
		t.Fatalf("parseLogs returned error: %v", err)
	}

	txs := parsed[txHash.String()]
	if len(txs) != 1 {
		t.Fatalf("expected 1 wallet transaction, got %d", len(txs))
	}

	expected := decimal.RequireFromString("1.234567")
	if !txs[0].Value.Equal(expected) {
		t.Fatalf("expected value %s, got %s", expected, txs[0].Value)
	}
	if txs[0].Address != to {
		t.Fatalf("expected address %s, got %s", to.Hex(), txs[0].Address.Hex())
	}
	if txs[0].Token == nil || *txs[0].Token != token {
		t.Fatalf("expected token %s, got %v", token.Hex(), txs[0].Token)
	}
}

func TestParseLogsRequiresTokenDecimals(t *testing.T) {
	client := &EthClient{}
	token := common.HexToAddress("0x0000000000000000000000000000000000000010")
	to := common.HexToAddress("0x0000000000000000000000000000000000000030")

	wallets := set.NewSet[address.EthereumAddress]()
	wallets.Add(to)
	tokens := set.NewSet[address.EthereumAddress]()
	tokens.Add(token)

	logs := []types.Log{
		{
			Address: token,
			Topics: []common.Hash{
				TransferSignature,
				common.Hash{},
				common.BytesToHash(to.Bytes()),
			},
			Data: common.LeftPadBytes(big.NewInt(1).Bytes(), 32),
		},
	}

	_, err := client.parseLogs(logs, wallets, tokens, nil)
	if err == nil {
		t.Fatal("expected missing decimals error")
	}
}

func TestParseLogsOutgoingUsesWalletAddress(t *testing.T) {
	client := &EthClient{}
	token := common.HexToAddress("0x0000000000000000000000000000000000000010")
	from := common.HexToAddress("0x0000000000000000000000000000000000000020")
	to := common.HexToAddress("0x0000000000000000000000000000000000000030")
	txHash := common.HexToHash("0xbeef")

	wallets := set.NewSet[address.EthereumAddress]()
	wallets.Add(from)
	tokens := set.NewSet[address.EthereumAddress]()
	tokens.Add(token)

	logs := []types.Log{
		{
			Address: token,
			Topics: []common.Hash{
				TransferSignature,
				common.BytesToHash(from.Bytes()),
				common.BytesToHash(to.Bytes()),
			},
			Data:   common.LeftPadBytes(big.NewInt(500).Bytes(), 32),
			TxHash: txHash,
		},
	}

	parsed, err := client.parseLogs(logs, wallets, tokens, map[address.EthereumAddress]int{token: 2})
	if err != nil {
		t.Fatalf("parseLogs returned error: %v", err)
	}

	txs := parsed[txHash.String()]
	if len(txs) != 1 {
		t.Fatalf("expected 1 wallet transaction, got %d", len(txs))
	}
	if txs[0].Address != from {
		t.Fatalf("expected address %s, got %s", from.Hex(), txs[0].Address.Hex())
	}
	expected := decimal.RequireFromString("-5")
	if !txs[0].Value.Equal(expected) {
		t.Fatalf("expected value %s, got %s", expected, txs[0].Value)
	}
}
