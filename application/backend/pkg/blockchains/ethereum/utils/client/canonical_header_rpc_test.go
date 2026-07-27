package client

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type canonicalHeaderRPCService struct {
	header           json.RawMessage
	err              error
	calls            int
	position         string
	fullTransactions bool
}

func (s *canonicalHeaderRPCService) GetBlockByNumber(
	_ context.Context,
	position string,
	fullTransactions bool,
) (json.RawMessage, error) {
	s.calls++
	s.position = position
	s.fullTransactions = fullTransactions
	return s.header, s.err
}

func TestCanonicalHeaderAtHashForwardsExactCanonicalPosition(t *testing.T) {
	header := canonicalHeaderFixture(big.NewInt(42), big.NewInt(1_000_000_000))
	service := &canonicalHeaderRPCService{header: marshalCanonicalHeader(t, header)}
	client := newCanonicalHeaderInProcessClient(t, service)

	position, baseFee, err := client.CanonicalHeaderAtHash(
		context.Background(), header.Hash(), header.Number.Int64(),
	)
	if err != nil || position != 42 || baseFee.Cmp(header.BaseFee) != 0 {
		t.Fatalf("CanonicalHeaderAtHash = %d, %v, %v", position, baseFee, err)
	}
	if service.calls != 1 || service.position != "0x2a" || service.fullTransactions {
		t.Fatalf("header RPC = calls:%d position:%q full:%t",
			service.calls, service.position, service.fullTransactions)
	}

	baseFee.SetInt64(0)
	if header.BaseFee.Sign() == 0 {
		t.Fatal("returned base fee aliases the fixture")
	}
}

func TestCanonicalHeaderAtHashAcceptsLegacyHeader(t *testing.T) {
	header := canonicalHeaderFixture(big.NewInt(7), nil)
	client := newCanonicalHeaderInProcessClient(t, &canonicalHeaderRPCService{
		header: marshalCanonicalHeader(t, header),
	})

	position, baseFee, err := client.CanonicalHeaderAtHash(
		context.Background(), header.Hash(), header.Number.Int64(),
	)
	if err != nil || position != 7 || baseFee != nil {
		t.Fatalf("CanonicalHeaderAtHash = %d, %v, %v", position, baseFee, err)
	}
}

func TestCanonicalHeaderAtHashRejectsInvalidInputs(t *testing.T) {
	connected := newCanonicalHeaderInProcessClient(t, &canonicalHeaderRPCService{})
	hash := common.HexToHash("0x01")
	tests := []struct {
		name             string
		client           *EthereumClient
		ctx              context.Context
		hash             common.Hash
		expectedPosition int64
		want             error
	}{
		{name: "nil client", ctx: context.Background(), hash: hash, expectedPosition: 1, want: ErrUninitialized},
		{name: "uninitialized", client: &EthereumClient{}, ctx: context.Background(), hash: hash, expectedPosition: 1, want: ErrUninitialized},
		{name: "nil context", client: connected, hash: hash, expectedPosition: 1, want: ErrInvalidCanonicalStateResponse},
		{name: "zero hash", client: connected, ctx: context.Background(), expectedPosition: 1, want: ErrInvalidCanonicalStateResponse},
		{name: "negative expected position", client: connected, ctx: context.Background(), hash: hash, expectedPosition: -1, want: ErrInvalidCanonicalStateResponse},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := test.client.CanonicalHeaderAtHash(
				test.ctx, test.hash, test.expectedPosition,
			)
			if !errors.Is(err, test.want) {
				t.Fatalf("error = %T %v, want %v", err, err, test.want)
			}
		})
	}
}

func TestCanonicalHeaderAtHashRejectsMalformedEvidence(t *testing.T) {
	overflowPosition := canonicalHeaderFixture(new(big.Int).Lsh(big.NewInt(1), 63), big.NewInt(1))
	canonical := canonicalHeaderFixture(big.NewInt(1), big.NewInt(1))
	orphan := canonicalHeaderFixture(big.NewInt(1), big.NewInt(2))
	tests := []struct {
		name             string
		header           *types.Header
		requested        common.Hash
		expectedPosition int64
	}{
		{
			name: "orphan hash is not canonical at position", header: canonical,
			requested: orphan.Hash(), expectedPosition: 1,
		},
		{
			name: "returned position differs", header: canonical,
			requested: canonical.Hash(), expectedPosition: 2,
		},
		{
			name: "position exceeds int64", header: overflowPosition,
			requested: overflowPosition.Hash(), expectedPosition: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := newCanonicalHeaderInProcessClient(t, &canonicalHeaderRPCService{
				header: marshalCanonicalHeader(t, test.header),
			})
			_, _, err := client.CanonicalHeaderAtHash(
				context.Background(), test.requested, test.expectedPosition,
			)
			if !errors.Is(err, ErrInvalidCanonicalStateResponse) {
				t.Fatalf("error = %T %v, want %v", err, err, ErrInvalidCanonicalStateResponse)
			}
		})
	}
}

func TestCanonicalHeaderAtHashRedactsAndUnwrapsRPCFailures(t *testing.T) {
	service := &canonicalHeaderRPCService{err: errors.New("provider-secret stale header")}
	client := newCanonicalHeaderInProcessClient(t, service)

	_, _, err := client.CanonicalHeaderAtHash(
		context.Background(), common.HexToHash("0x01"), 1,
	)
	var rpcErr *CanonicalStateRPCError
	if !errors.As(err, &rpcErr) {
		t.Fatalf("error = %T %v, want CanonicalStateRPCError", err, err)
	}
	if strings.Contains(err.Error(), "provider-secret") || strings.Contains(err.Error(), "stale header") {
		t.Fatalf("canonical header RPC error leaked provider detail: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = client.CanonicalHeaderAtHash(ctx, common.HexToHash("0x02"), 2)
	if !errors.Is(err, context.Canceled) || !errors.As(err, &rpcErr) {
		t.Fatalf("canceled error = %T %v, want wrapped context.Canceled", err, err)
	}
}

func canonicalHeaderFixture(number, baseFee *big.Int) *types.Header {
	return &types.Header{
		ParentHash:  common.HexToHash("0x01"),
		UncleHash:   types.EmptyUncleHash,
		Coinbase:    common.HexToAddress("0x1000000000000000000000000000000000000001"),
		Root:        common.HexToHash("0x02"),
		TxHash:      types.EmptyTxsHash,
		ReceiptHash: types.EmptyReceiptsHash,
		Difficulty:  big.NewInt(1),
		Number:      number,
		GasLimit:    30_000_000,
		GasUsed:     21_000,
		Time:        1_700_000_000,
		Extra:       []byte{},
		BaseFee:     baseFee,
	}
}

func marshalCanonicalHeader(t *testing.T, header *types.Header) json.RawMessage {
	t.Helper()
	payload, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func newCanonicalHeaderInProcessClient(
	t *testing.T,
	service *canonicalHeaderRPCService,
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
