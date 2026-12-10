package client

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type canonicalERC20CallArg struct {
	From  *common.Address `json:"from"`
	To    *common.Address `json:"to"`
	Input hexutil.Bytes   `json:"input"`
}

type canonicalERC20BalanceRPCService struct {
	result   []byte
	null     bool
	err      error
	calls    int
	call     canonicalERC20CallArg
	selector gethrpc.BlockNumberOrHash
}

func (s *canonicalERC20BalanceRPCService) Call(
	_ context.Context,
	call canonicalERC20CallArg,
	selector gethrpc.BlockNumberOrHash,
) (*hexutil.Bytes, error) {
	s.calls++
	s.call = call
	s.selector = selector
	if s.err != nil {
		return nil, s.err
	}
	if s.null {
		return nil, nil
	}
	result := hexutil.Bytes(bytes.Clone(s.result))
	return &result, nil
}

func TestERC20BalanceAtCanonicalHashUsesExactCallAndRequiredCanonicalSelector(t *testing.T) {
	result := make([]byte, 32)
	result[30], result[31] = 0x12, 0x34
	service := &canonicalERC20BalanceRPCService{result: result}
	client := newCanonicalERC20BalanceInProcessClient(t, service)
	account := common.HexToAddress("0x1000000000000000000000000000000000000001")
	contract := common.HexToAddress("0x2000000000000000000000000000000000000002")
	blockHash := common.HexToHash("0x1234")

	balance, err := client.ERC20BalanceAtCanonicalHash(
		context.Background(), account, contract, blockHash,
	)
	if err != nil || balance.Cmp(big.NewInt(0x1234)) != 0 {
		t.Fatalf("ERC20BalanceAtCanonicalHash = %v, %v", balance, err)
	}
	wantData := make([]byte, 4+32)
	copy(wantData[:4], crypto.Keccak256([]byte("balanceOf(address)"))[:4])
	copy(wantData[4+12:], account[:])
	if service.calls != 1 || service.call.From == nil || *service.call.From != account ||
		service.call.To == nil || *service.call.To != contract ||
		!bytes.Equal(service.call.Input, wantData) || service.selector.BlockNumber != nil ||
		service.selector.BlockHash == nil || *service.selector.BlockHash != blockHash ||
		!service.selector.RequireCanonical {
		t.Fatalf("canonical ERC-20 call = calls:%d call:%+v selector:%+v",
			service.calls, service.call, service.selector)
	}
	result[31] = 0xff
	if balance.Cmp(big.NewInt(0x1234)) != 0 {
		t.Fatalf("returned balance aliased provider bytes: %v", balance)
	}
}

func TestERC20BalanceAtCanonicalHashAcceptsZeroAndMaximum(t *testing.T) {
	maximumBytes := bytes.Repeat([]byte{0xff}, 32)
	maximum := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	for _, test := range []struct {
		name   string
		result []byte
		want   *big.Int
	}{
		{name: "zero", result: make([]byte, 32), want: new(big.Int)},
		{name: "maximum", result: maximumBytes, want: maximum},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &canonicalERC20BalanceRPCService{result: test.result}
			client := newCanonicalERC20BalanceInProcessClient(t, service)
			balance, err := client.ERC20BalanceAtCanonicalHash(
				t.Context(),
				common.HexToAddress("0x1000000000000000000000000000000000000001"),
				common.HexToAddress("0x2000000000000000000000000000000000000002"),
				common.HexToHash("0x01"),
			)
			if err != nil || balance.Cmp(test.want) != 0 || service.calls != 1 {
				t.Fatalf("canonical token balance = %v, %v, calls=%d", balance, err, service.calls)
			}
		})
	}
}

func TestERC20BalanceAtCanonicalHashRejectsInvalidInputsWithoutRPC(t *testing.T) {
	service := &canonicalERC20BalanceRPCService{result: make([]byte, 32)}
	connected := newCanonicalERC20BalanceInProcessClient(t, service)
	account := common.HexToAddress("0x1000000000000000000000000000000000000001")
	contract := common.HexToAddress("0x2000000000000000000000000000000000000002")
	hash := common.HexToHash("0x01")
	for _, test := range []struct {
		name     string
		client   *EthereumClient
		ctx      context.Context
		account  common.Address
		contract common.Address
		hash     common.Hash
		want     error
	}{
		{name: "nil client", ctx: t.Context(), account: account, contract: contract, hash: hash, want: ErrUninitialized},
		{name: "uninitialized client", client: &EthereumClient{}, ctx: t.Context(), account: account, contract: contract, hash: hash, want: ErrUninitialized},
		{name: "nil context", client: connected, account: account, contract: contract, hash: hash, want: ErrInvalidCanonicalStateResponse},
		{name: "zero account", client: connected, ctx: t.Context(), contract: contract, hash: hash, want: ErrInvalidCanonicalStateResponse},
		{name: "zero contract", client: connected, ctx: t.Context(), account: account, hash: hash, want: ErrInvalidCanonicalStateResponse},
		{name: "zero block hash", client: connected, ctx: t.Context(), account: account, contract: contract, want: ErrInvalidCanonicalStateResponse},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := service.calls
			_, err := test.client.ERC20BalanceAtCanonicalHash(
				test.ctx, test.account, test.contract, test.hash,
			)
			if !errors.Is(err, test.want) {
				t.Fatalf("error = %T %v, want exact %T %v", err, err, test.want, test.want)
			}
			if service.calls != before {
				t.Fatalf("invalid input made %d RPC calls, want none", service.calls-before)
			}
		})
	}
}

func TestERC20BalanceAtCanonicalHashRejectsInvalidResponsesWithoutFallback(t *testing.T) {
	for _, test := range []struct {
		name   string
		null   bool
		result []byte
	}{
		{name: "null", null: true},
		{name: "empty", result: []byte{}},
		{name: "short", result: make([]byte, 31)},
		{name: "long", result: make([]byte, 33)},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := &canonicalERC20BalanceRPCService{null: test.null, result: test.result}
			client := newCanonicalERC20BalanceInProcessClient(t, service)
			_, err := client.ERC20BalanceAtCanonicalHash(
				t.Context(),
				common.HexToAddress("0x1000000000000000000000000000000000000001"),
				common.HexToAddress("0x2000000000000000000000000000000000000002"),
				common.HexToHash("0x01"),
			)
			if !errors.Is(err, ErrInvalidCanonicalStateResponse) {
				t.Fatalf("error = %T %v, want exact ErrInvalidCanonicalStateResponse", err, err)
			}
			if service.calls != 1 {
				t.Fatalf("invalid response made %d calls, want exactly one", service.calls)
			}
		})
	}
}

func TestERC20BalanceAtCanonicalHashRedactsAndUnwrapsProviderFailure(t *testing.T) {
	cause := errors.New("provider-secret noncanonical token state")
	service := &canonicalERC20BalanceRPCService{err: cause}
	client := newCanonicalERC20BalanceInProcessClient(t, service)

	_, err := client.ERC20BalanceAtCanonicalHash(
		t.Context(),
		common.HexToAddress("0x1000000000000000000000000000000000000001"),
		common.HexToAddress("0x2000000000000000000000000000000000000002"),
		common.HexToHash("0x01"),
	)
	var rpcErr *CanonicalStateRPCError
	if !errors.As(err, &rpcErr) || rpcErr.Unwrap() == nil {
		t.Fatalf("error = %T %v, want wrapped CanonicalStateRPCError", err, err)
	}
	if strings.Contains(err.Error(), "provider-secret") || strings.Contains(err.Error(), "noncanonical") {
		t.Fatalf("canonical RPC error leaked provider detail: %v", err)
	}
	if service.calls != 1 {
		t.Fatalf("provider failure made %d calls, want exactly one", service.calls)
	}
}

func newCanonicalERC20BalanceInProcessClient(
	t *testing.T,
	service *canonicalERC20BalanceRPCService,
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
