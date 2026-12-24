package client

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type canonicalGasCallArg struct {
	From                 *common.Address `json:"from"`
	To                   *common.Address `json:"to"`
	Input                hexutil.Bytes   `json:"input"`
	Value                *hexutil.Big    `json:"value"`
	Gas                  *hexutil.Uint64 `json:"gas"`
	GasPrice             *hexutil.Big    `json:"gasPrice"`
	MaxFeePerGas         *hexutil.Big    `json:"maxFeePerGas"`
	MaxPriorityFeePerGas *hexutil.Big    `json:"maxPriorityFeePerGas"`
}

type canonicalGasRPCService struct {
	result   uint64
	null     bool
	err      error
	calls    int
	call     canonicalGasCallArg
	selector gethrpc.BlockNumberOrHash
}

func (service *canonicalGasRPCService) EstimateGas(
	_ context.Context,
	call canonicalGasCallArg,
	selector gethrpc.BlockNumberOrHash,
) (*hexutil.Uint64, error) {
	service.calls++
	service.call = call
	service.selector = selector
	if service.err != nil {
		return nil, service.err
	}
	if service.null {
		return nil, nil
	}
	result := hexutil.Uint64(service.result)
	return &result, nil
}

func TestEstimateGasAtCanonicalHashUsesRequiredCanonicalSelector(t *testing.T) {
	service := &canonicalGasRPCService{result: 51_234}
	client := newInProcessClient(t, service)
	from := common.HexToAddress("0x1000000000000000000000000000000000000001")
	to := common.HexToAddress("0x2000000000000000000000000000000000000002")
	hash := common.HexToHash("0x1234")
	data := []byte{0xa9, 0x05, 0x9c, 0xbb}

	gas, err := client.EstimateGasAtCanonicalHash(t.Context(), ethereum.CallMsg{
		From: from, To: &to, Value: big.NewInt(0), Data: data,
	}, hash)
	if err != nil || gas != service.result {
		t.Fatalf("EstimateGasAtCanonicalHash = %d, %v", gas, err)
	}
	if service.calls != 1 || service.call.From == nil || *service.call.From != from ||
		service.call.To == nil || *service.call.To != to ||
		!bytes.Equal(service.call.Input, data) || service.call.Value == nil ||
		service.call.Value.ToInt().Sign() != 0 || service.call.Gas != nil ||
		service.call.GasPrice != nil || service.call.MaxFeePerGas != nil ||
		service.call.MaxPriorityFeePerGas != nil || service.selector.BlockNumber != nil ||
		service.selector.BlockHash == nil || *service.selector.BlockHash != hash ||
		!service.selector.RequireCanonical {
		t.Fatalf("canonical gas RPC = calls:%d call:%+v selector:%+v",
			service.calls, service.call, service.selector)
	}
}

func TestEstimateGasAtCanonicalHashRejectsInvalidAndRedactsProviderResponse(t *testing.T) {
	for _, test := range []struct {
		name    string
		service *canonicalGasRPCService
		rpc     bool
	}{
		{name: "null", service: &canonicalGasRPCService{null: true}},
		{name: "zero", service: &canonicalGasRPCService{}},
		{name: "provider", service: &canonicalGasRPCService{err: errors.New("provider-secret estimate failure")}, rpc: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newInProcessClient(t, test.service)
			from := common.HexToAddress("0x1000000000000000000000000000000000000001")
			to := common.HexToAddress("0x2000000000000000000000000000000000000002")
			_, err := client.EstimateGasAtCanonicalHash(
				t.Context(), ethereum.CallMsg{From: from, To: &to}, common.HexToHash("0x01"),
			)
			if test.rpc {
				var rpcErr *CanonicalStateRPCError
				if !errors.As(err, &rpcErr) || rpcErr.Unwrap() == nil ||
					strings.Contains(err.Error(), "provider-secret") {
					t.Fatalf("provider error = %T %v", err, err)
				}
			} else if !errors.Is(err, ErrInvalidCanonicalStateResponse) {
				t.Fatalf("invalid response error = %T %v", err, err)
			}
			if test.service.calls != 1 {
				t.Fatalf("response made %d calls, want one", test.service.calls)
			}
		})
	}
}
