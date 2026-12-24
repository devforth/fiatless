package client

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type canonicalBalanceRPCService struct {
	balance  *big.Int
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
	value := hexutil.Big(*new(big.Int).Set(s.balance))
	return &value, nil
}

func TestBalanceAtCanonicalHashUsesRequiredCanonicalSelector(t *testing.T) {
	maximum := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	service := &canonicalBalanceRPCService{balance: maximum}
	client := newInProcessClient(t, service)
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
	client := newInProcessClient(t, service)

	balance, err := client.BalanceAtCanonicalHash(
		context.Background(), common.Address{}, common.HexToHash("0x01"),
	)
	if err != nil || balance.Sign() != 0 || service.calls != 1 {
		t.Fatalf("zero canonical balance = %v, %v, calls=%d", balance, err, service.calls)
	}
}
