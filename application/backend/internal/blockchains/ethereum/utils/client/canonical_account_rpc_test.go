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
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type canonicalAccountCallArg struct {
	From  *common.Address `json:"from"`
	To    *common.Address `json:"to"`
	Input hexutil.Bytes   `json:"input"`
	Value *hexutil.Big    `json:"value"`
}

type failingCanonicalAccountRPCService struct{ err error }

func (service *failingCanonicalAccountRPCService) GetCode(
	_ context.Context,
	_ common.Address,
	_ gethrpc.BlockNumberOrHash,
) (*hexutil.Bytes, error) {
	return nil, service.err
}

func (service *failingCanonicalAccountRPCService) Call(
	_ context.Context,
	_ canonicalAccountCallArg,
	_ gethrpc.BlockNumberOrHash,
) (*hexutil.Bytes, error) {
	return nil, service.err
}

type canonicalAccountRPCService struct {
	codeResult []byte
	callResult []byte
	codeNull   bool
	callNull   bool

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
	if service.codeNull {
		return nil, nil
	}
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
	if service.callNull {
		return nil, nil
	}
	result := hexutil.Bytes(bytes.Clone(service.callResult))
	return &result, nil
}

func TestCanonicalAccountStateRPCUsesRequiredCanonicalHash(t *testing.T) {
	service := &canonicalAccountRPCService{
		codeResult: []byte{0xef, 0x01, 0x00},
		callResult: append(make([]byte, 31), 1),
	}
	client := newCanonicalAccountInProcessClient(t, service)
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

func TestCanonicalAccountStateRPCRejectsNullAndInvalidInputs(t *testing.T) {
	service := &canonicalAccountRPCService{codeNull: true, callNull: true}
	client := newCanonicalAccountInProcessClient(t, service)
	from := common.HexToAddress("0x1000000000000000000000000000000000000001")
	to := common.HexToAddress("0x2000000000000000000000000000000000000002")
	hash := common.HexToHash("0x01")

	if _, err := client.CodeAtCanonicalHash(t.Context(), from, hash); !errors.Is(err, ErrInvalidCanonicalStateResponse) {
		t.Fatalf("null code error = %T %v", err, err)
	}
	if _, err := client.CallAtCanonicalHash(t.Context(), ethereum.CallMsg{
		From: from, To: &to, Data: []byte{1},
	}, hash); !errors.Is(err, ErrInvalidCanonicalStateResponse) {
		t.Fatalf("null call error = %T %v", err, err)
	}
	beforeCode, beforeCall := service.codeCalls, service.callCalls
	var noContext context.Context
	if _, err := client.CodeAtCanonicalHash(noContext, from, hash); !errors.Is(err, ErrInvalidCanonicalStateResponse) {
		t.Fatalf("nil-context code error = %T %v", err, err)
	}
	if _, err := client.CallAtCanonicalHash(t.Context(), ethereum.CallMsg{
		From: from, To: &to,
	}, hash); !errors.Is(err, ErrInvalidCanonicalStateResponse) {
		t.Fatalf("empty-input call error = %T %v", err, err)
	}
	if service.codeCalls != beforeCode || service.callCalls != beforeCall {
		t.Fatal("invalid canonical account request reached RPC")
	}
}

func TestCanonicalAccountStateRPCRedactsAndUnwrapsFailures(t *testing.T) {
	cause := errors.New("provider-secret account failure")
	client := newCanonicalAccountInProcessClient(
		t, &failingCanonicalAccountRPCService{err: cause},
	)
	from := common.HexToAddress("0x1000000000000000000000000000000000000001")
	to := common.HexToAddress("0x2000000000000000000000000000000000000002")
	hash := common.HexToHash("0x01")

	for name, invoke := range map[string]func(context.Context) error{
		"code": func(ctx context.Context) error {
			_, err := client.CodeAtCanonicalHash(ctx, from, hash)
			return err
		},
		"call": func(ctx context.Context) error {
			_, err := client.CallAtCanonicalHash(ctx, ethereum.CallMsg{
				From: from, To: &to, Data: []byte{1},
			}, hash)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := invoke(t.Context())
			var rpcError *CanonicalStateRPCError
			if !errors.As(err, &rpcError) || errors.Unwrap(rpcError) == nil {
				t.Fatalf("provider error = %T %v", err, err)
			}
			if strings.Contains(err.Error(), "provider-secret") ||
				strings.Contains(err.Error(), "account failure") {
				t.Fatalf("provider detail leaked: %v", err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err = invoke(ctx)
			if !errors.As(err, &rpcError) || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled error = %T %v", err, err)
			}
		})
	}
}

func newCanonicalAccountInProcessClient(
	t *testing.T,
	service any,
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
