package client

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type canonicalBalanceRPCService struct {
	balance  *big.Int
	err      error
	calls    int
	account  common.Address
	selector gethrpc.BlockNumberOrHash
}

func (s *canonicalBalanceRPCService) GetBalance(
	_ context.Context,
	account common.Address,
	selector gethrpc.BlockNumberOrHash,
) (*hexutil.Big, error) {
	s.calls++
	s.account = account
	s.selector = selector
	if s.err != nil {
		return nil, s.err
	}
	if s.balance == nil {
		return nil, nil
	}
	value := hexutil.Big(*new(big.Int).Set(s.balance))
	return &value, nil
}

func TestBalanceAtCanonicalHashUsesRequiredCanonicalSelector(t *testing.T) {
	maximum := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	service := &canonicalBalanceRPCService{balance: maximum}
	client := newCanonicalBalanceInProcessClient(t, service)
	account := common.HexToAddress("0x1000000000000000000000000000000000000001")
	blockHash := common.HexToHash("0x1234")

	balance, err := client.BalanceAtCanonicalHash(context.Background(), account, blockHash)
	if err != nil || balance.Cmp(maximum) != 0 {
		t.Fatalf("BalanceAtCanonicalHash = %v, %v", balance, err)
	}
	if service.calls != 1 || service.account != account || service.selector.BlockNumber != nil ||
		service.selector.BlockHash == nil || *service.selector.BlockHash != blockHash ||
		!service.selector.RequireCanonical {
		t.Fatalf("canonical balance call = calls:%d account:%s selector:%+v", service.calls, service.account, service.selector)
	}
}

func TestBalanceAtCanonicalHashAcceptsZero(t *testing.T) {
	service := &canonicalBalanceRPCService{balance: new(big.Int)}
	client := newCanonicalBalanceInProcessClient(t, service)

	balance, err := client.BalanceAtCanonicalHash(
		context.Background(), common.Address{}, common.HexToHash("0x01"),
	)
	if err != nil || balance.Sign() != 0 || service.calls != 1 {
		t.Fatalf("zero canonical balance = %v, %v, calls=%d", balance, err, service.calls)
	}
}

func TestBalanceAtCanonicalHashRejectsInvalidInputsAndResponses(t *testing.T) {
	overflow := new(big.Int).Lsh(big.NewInt(1), 256)
	tests := []struct {
		name      string
		client    *EthereumClient
		connected bool
		balance   *big.Int
		hash      common.Hash
		wantErr   error
		wantRPC   bool
		wantCalls int
	}{
		{name: "nil client", hash: common.HexToHash("0x01"), wantErr: ErrUninitialized},
		{name: "uninitialized", client: &EthereumClient{}, hash: common.HexToHash("0x01"), wantErr: ErrUninitialized},
		{name: "zero hash", connected: true, balance: big.NewInt(1), wantErr: ErrInvalidCanonicalStateResponse},
		{name: "null response", connected: true, hash: common.HexToHash("0x01"), wantErr: ErrInvalidCanonicalStateResponse, wantCalls: 1},
		{name: "overflow", connected: true, balance: overflow, hash: common.HexToHash("0x01"), wantRPC: true, wantCalls: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &canonicalBalanceRPCService{balance: test.balance}
			client := test.client
			if test.connected {
				client = newCanonicalBalanceInProcessClient(t, service)
			}
			_, err := client.BalanceAtCanonicalHash(context.Background(), common.Address{}, test.hash)
			if rpcErr := (*CanonicalStateRPCError)(nil); test.wantRPC != errors.As(err, &rpcErr) {
				t.Fatalf("error = %T %v, want CanonicalStateRPCError=%t", err, err, test.wantRPC)
			}
			if !test.wantRPC && !errors.Is(err, test.wantErr) {
				t.Fatalf("error = %T %v, want exact %T %v", err, err, test.wantErr, test.wantErr)
			}
			if service.calls != test.wantCalls {
				t.Fatalf("RPC calls = %d, want %d", service.calls, test.wantCalls)
			}
		})
	}
}

func TestBalanceAtCanonicalHashRedactsProviderFailureWithoutFallback(t *testing.T) {
	service := &canonicalBalanceRPCService{err: errors.New("provider-secret noncanonical block")}
	client := newCanonicalBalanceInProcessClient(t, service)

	_, err := client.BalanceAtCanonicalHash(
		context.Background(), common.Address{}, common.HexToHash("0x01"),
	)
	var rpcErr *CanonicalStateRPCError
	if !errors.As(err, &rpcErr) {
		t.Fatalf("error = %T %v, want CanonicalStateRPCError", err, err)
	}
	if strings.Contains(err.Error(), "provider-secret") || strings.Contains(err.Error(), "noncanonical") {
		t.Fatalf("canonical RPC error leaked provider detail: %v", err)
	}
	if service.calls != 1 {
		t.Fatalf("canonical RPC failure made %d calls, want exactly one", service.calls)
	}
}

func newCanonicalBalanceInProcessClient(
	t *testing.T,
	service *canonicalBalanceRPCService,
) *EthereumClient {
	t.Helper()
	server := gethrpc.NewServer()
	if err := server.RegisterName("eth", service); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	rpcClient := gethrpc.DialInProc(server)
	t.Cleanup(rpcClient.Close)
	return &EthereumClient{rpcClient: rpcClient, ethClient: ethclient.NewClient(rpcClient)}
}
