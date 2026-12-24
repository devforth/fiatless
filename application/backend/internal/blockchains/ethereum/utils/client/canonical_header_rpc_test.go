package client

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

type canonicalHeaderRPCService struct {
	header           json.RawMessage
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
	return s.header, nil
}

func TestCanonicalHeaderAtHashForwardsExactCanonicalPosition(t *testing.T) {
	header := canonicalHeaderFixture(big.NewInt(42), big.NewInt(1_000_000_000))
	service := &canonicalHeaderRPCService{header: marshalCanonicalHeader(t, header)}
	client := newInProcessClient(t, service)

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
	client := newInProcessClient(t, &canonicalHeaderRPCService{
		header: marshalCanonicalHeader(t, header),
	})

	position, baseFee, err := client.CanonicalHeaderAtHash(
		context.Background(), header.Hash(), header.Number.Int64(),
	)
	if err != nil || position != 7 || baseFee != nil {
		t.Fatalf("CanonicalHeaderAtHash = %d, %v, %v", position, baseFee, err)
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
			client := newInProcessClient(t, &canonicalHeaderRPCService{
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
