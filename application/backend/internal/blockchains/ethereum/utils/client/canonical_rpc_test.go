package client

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"sync"
	"testing"

	chainsyncevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

var (
	_ chainsyncevm.RPC         = (*EthereumClient)(nil)
	_ runtimeconfig.ChainIDRPC = (*EthereumClient)(nil)
)

type recordedRPCCall struct {
	Method string
	Params []any
}

type canonicalRPCService struct {
	mu          sync.Mutex
	calls       []recordedRPCCall
	headerJSON  json.RawMessage
	blockJSON   json.RawMessage
	receiptJSON json.RawMessage
}

func (s *canonicalRPCService) record(method string, params ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, recordedRPCCall{Method: method, Params: params})
}

func (s *canonicalRPCService) ChainId(context.Context) (hexutil.Big, error) {
	s.record("eth_chainId")
	return hexutil.Big(*big.NewInt(1337)), nil
}

func (s *canonicalRPCService) GetBlockByNumber(_ context.Context, number string, fullTransactions bool) (json.RawMessage, error) {
	s.record("eth_getBlockByNumber", number, fullTransactions)
	if fullTransactions {
		return s.blockJSON, nil
	}
	return s.headerJSON, nil
}

func (s *canonicalRPCService) GetTransactionReceipt(_ context.Context, hash common.Hash) (json.RawMessage, error) {
	s.record("eth_getTransactionReceipt", hash.Hex())
	return s.receiptJSON, nil
}

func TestCanonicalRPCForwarding(t *testing.T) {
	header := &types.Header{
		ParentHash:  common.HexToHash("0x01"),
		UncleHash:   types.EmptyUncleHash,
		Coinbase:    common.HexToAddress("0x1000000000000000000000000000000000000001"),
		Root:        common.HexToHash("0x02"),
		TxHash:      types.EmptyTxsHash,
		ReceiptHash: types.EmptyReceiptsHash,
		Difficulty:  big.NewInt(1),
		Number:      big.NewInt(42),
		GasLimit:    30_000_000,
		GasUsed:     21_000,
		Time:        1_700_000_000,
		Extra:       []byte{},
		BaseFee:     big.NewInt(1_000_000_000),
	}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	var blockPayload map[string]any
	if err := json.Unmarshal(headerJSON, &blockPayload); err != nil {
		t.Fatal(err)
	}
	blockPayload["hash"] = header.Hash()
	blockPayload["transactions"] = []any{}
	blockPayload["uncles"] = []any{}
	blockJSON, err := json.Marshal(blockPayload)
	if err != nil {
		t.Fatal(err)
	}
	txHash := common.HexToHash("0x1234")
	receipt := &types.Receipt{
		Type: types.LegacyTxType, Status: types.ReceiptStatusSuccessful,
		CumulativeGasUsed: 21_000, Logs: []*types.Log{},
		TxHash: txHash, GasUsed: 21_000, EffectiveGasPrice: big.NewInt(1_000_000_000),
		BlockHash: header.Hash(), BlockNumber: new(big.Int).Set(header.Number),
	}
	receiptJSON, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}

	service := &canonicalRPCService{
		calls:      make([]recordedRPCCall, 0, 5),
		headerJSON: headerJSON, blockJSON: blockJSON, receiptJSON: receiptJSON,
	}
	server := gethrpc.NewServer()
	if err := server.RegisterName("eth", service); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	rpcClient := gethrpc.DialInProc(server)
	t.Cleanup(rpcClient.Close)
	client := &EthereumClient{rpcClient: rpcClient, ethClient: ethclient.NewClient(rpcClient)}
	ctx := context.Background()

	chainID, err := client.ChainID(ctx)
	if err != nil || chainID.Cmp(big.NewInt(1337)) != 0 {
		t.Fatalf("ChainID = %v, %v", chainID, err)
	}
	numericHeader, err := client.HeaderByNumber(ctx, big.NewInt(42))
	if err != nil || numericHeader.Hash() != header.Hash() {
		t.Fatalf("HeaderByNumber = %#v, %v", numericHeader, err)
	}
	safeHeader, err := client.HeaderByNumber(ctx, big.NewInt(int64(gethrpc.SafeBlockNumber)))
	if err != nil || safeHeader.Hash() != header.Hash() {
		t.Fatalf("safe HeaderByNumber = %#v, %v", safeHeader, err)
	}
	block, err := client.BlockByNumber(ctx, big.NewInt(42))
	if err != nil || block.NumberU64() != 42 || block.Hash() != header.Hash() {
		t.Fatalf("BlockByNumber = %#v, %v", block, err)
	}
	observedReceipt, err := client.TransactionReceipt(ctx, txHash)
	if err != nil || observedReceipt.TxHash != txHash || observedReceipt.BlockNumber.Cmp(header.Number) != 0 {
		t.Fatalf("TransactionReceipt = %#v, %v", observedReceipt, err)
	}

	service.mu.Lock()
	defer service.mu.Unlock()
	wantCalls := []struct {
		method string
		params []any
	}{
		{method: "eth_chainId"},
		{method: "eth_getBlockByNumber", params: []any{"0x2a", false}},
		{method: "eth_getBlockByNumber", params: []any{"safe", false}},
		{method: "eth_getBlockByNumber", params: []any{"0x2a", true}},
		{method: "eth_getTransactionReceipt", params: []any{txHash.Hex()}},
	}
	if len(service.calls) != len(wantCalls) {
		t.Fatalf("JSON-RPC calls = %#v", service.calls)
	}
	for index, want := range wantCalls {
		if service.calls[index].Method != want.method || !reflect.DeepEqual(service.calls[index].Params, want.params) {
			t.Fatalf("JSON-RPC call %d = %s %#v, want %s %#v", index, service.calls[index].Method, service.calls[index].Params, want.method, want.params)
		}
	}
}

func TestCanonicalRPCMethodsRejectNilAndUninitializedClient(t *testing.T) {
	tests := []struct {
		name   string
		client *EthereumClient
	}{
		{name: "nil"},
		{name: "uninitialized", client: &EthereumClient{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			if _, err := test.client.ChainID(ctx); !errors.Is(err, ErrUninitialized) {
				t.Fatalf("ChainID error = %v", err)
			}
			if _, err := test.client.HeaderByNumber(ctx, big.NewInt(1)); !errors.Is(err, ErrUninitialized) {
				t.Fatalf("HeaderByNumber error = %v", err)
			}
			if _, err := test.client.BlockByNumber(ctx, big.NewInt(1)); !errors.Is(err, ErrUninitialized) {
				t.Fatalf("BlockByNumber error = %v", err)
			}
			if _, err := test.client.TransactionReceipt(ctx, common.Hash{}); !errors.Is(err, ErrUninitialized) {
				t.Fatalf("TransactionReceipt error = %v", err)
			}
		})
	}
}
