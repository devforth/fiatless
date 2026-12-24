package client

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type canonicalAccountCallArg struct {
	From  *common.Address `json:"from"`
	To    *common.Address `json:"to"`
	Input hexutil.Bytes   `json:"input"`
	Value *hexutil.Big    `json:"value"`
}

type canonicalAccountRPCService struct {
	codeResult []byte
	callResult []byte

	codeCalls    int
	callCalls    int
	codeAccount  common.Address
	callArg      canonicalAccountCallArg
	codeSelector gethrpc.BlockNumberOrHash
	callSelector gethrpc.BlockNumberOrHash
}

func (service *canonicalAccountRPCService) GetCode(
	_ context.Context,
	account common.Address,
	selector gethrpc.BlockNumberOrHash,
) (*hexutil.Bytes, error) {
	service.codeCalls++
	service.codeAccount, service.codeSelector = account, selector
	result := hexutil.Bytes(bytes.Clone(service.codeResult))
	return &result, nil
}

func (service *canonicalAccountRPCService) Call(
	_ context.Context,
	call canonicalAccountCallArg,
	selector gethrpc.BlockNumberOrHash,
) (*hexutil.Bytes, error) {
	service.callCalls++
	service.callArg, service.callSelector = call, selector
	result := hexutil.Bytes(bytes.Clone(service.callResult))
	return &result, nil
}

func TestCanonicalAccountStateRPCUsesRequiredCanonicalHash(t *testing.T) {
	service := &canonicalAccountRPCService{
		codeResult: []byte{0xef, 0x01, 0x00},
		callResult: append(make([]byte, 31), 1),
	}
	client := newInProcessClient(t, service)
	from := common.HexToAddress("0x1000000000000000000000000000000000000001")
	to := common.HexToAddress("0x2000000000000000000000000000000000000002")
	hash := common.HexToHash("0x1234")
	input := []byte{0xa9, 0x05, 0x9c, 0xbb}

	code, err := client.CodeAtCanonicalHash(t.Context(), from, hash)
	if err != nil || !bytes.Equal(code, service.codeResult) {
		t.Fatalf("CodeAtCanonicalHash = %x, %v", code, err)
	}
	output, err := client.CallAtCanonicalHash(t.Context(), ethereum.CallMsg{
		From: from, To: &to, Value: big.NewInt(0), Data: input,
	}, hash)
	if err != nil || !bytes.Equal(output, service.callResult) {
		t.Fatalf("CallAtCanonicalHash = %x, %v", output, err)
	}
	if service.codeCalls != 1 || service.codeAccount != from ||
		service.codeSelector.BlockNumber != nil || service.codeSelector.BlockHash == nil ||
		*service.codeSelector.BlockHash != hash || !service.codeSelector.RequireCanonical {
		t.Fatalf("canonical code request = %+v", service)
	}
	if service.callCalls != 1 || service.callArg.From == nil || *service.callArg.From != from ||
		service.callArg.To == nil || *service.callArg.To != to ||
		!bytes.Equal(service.callArg.Input, input) || service.callArg.Value == nil ||
		service.callArg.Value.ToInt().Sign() != 0 || service.callSelector.BlockNumber != nil ||
		service.callSelector.BlockHash == nil || *service.callSelector.BlockHash != hash ||
		!service.callSelector.RequireCanonical {
		t.Fatalf("canonical call request = %+v", service)
	}
	service.codeResult[0], service.callResult[31] = 0, 0
	if code[0] != 0xef || output[31] != 1 {
		t.Fatal("canonical account RPC result aliases provider memory")
	}
}
