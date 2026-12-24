package client

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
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
	client := newInProcessClient(t, service)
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
			client := newInProcessClient(t, service)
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
			client := newInProcessClient(t, service)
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
