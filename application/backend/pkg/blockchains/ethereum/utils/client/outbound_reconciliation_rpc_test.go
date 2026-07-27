package client

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type reconciliationRPCService struct {
	wantHash    common.Hash
	transaction *types.Transaction
	err         error
}

func (s *reconciliationRPCService) GetTransactionByHash(
	_ context.Context,
	hash common.Hash,
) (any, error) {
	if hash != s.wantHash {
		return nil, errors.New("unexpected transaction hash")
	}
	if s.err != nil {
		return nil, s.err
	}
	if s.transaction == nil {
		return nil, nil
	}
	return s.transaction, nil
}

func TestTransactionByHashClassifiesFoundMissingAndProviderFailure(t *testing.T) {
	wire, hash := signedOutboundTestTransaction(t)
	var signed types.Transaction
	if err := signed.UnmarshalBinary(wire); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name        string
		transaction *types.Transaction
		providerErr error
		wantMissing bool
	}{
		{name: "found", transaction: &signed},
		{name: "missing", wantMissing: true},
		{name: "provider failure", providerErr: errors.New("provider-secret")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &reconciliationRPCService{
				wantHash: hash, transaction: test.transaction, err: test.providerErr,
			}
			client := newReconciliationInProcessClient(t, service)
			transaction, pending, err := client.TransactionByHash(t.Context(), hash)
			switch {
			case test.wantMissing:
				if !errors.Is(err, ethereum.NotFound) {
					t.Fatalf("error = %v, want ethereum.NotFound", err)
				}
			case test.providerErr != nil:
				var outboundError *OutboundRPCError
				if !errors.As(err, &outboundError) {
					t.Fatalf("error = %T %v, want OutboundRPCError", err, err)
				}
				if strings.Contains(err.Error(), "provider-secret") {
					t.Fatalf("outbound error leaked provider detail: %v", err)
				}
			default:
				if err != nil || transaction == nil || transaction.Hash() != hash || !pending {
					t.Fatalf("TransactionByHash = %v, pending=%t, err=%v", transaction, pending, err)
				}
			}
		})
	}
}

func TestTransactionByHashRejectsNilClient(t *testing.T) {
	var client *EthereumClient
	if _, _, err := client.TransactionByHash(t.Context(), common.Hash{}); !errors.Is(err, ErrUninitialized) {
		t.Fatalf("TransactionByHash error = %v", err)
	}
}

func newReconciliationInProcessClient(
	t *testing.T,
	service *reconciliationRPCService,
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
