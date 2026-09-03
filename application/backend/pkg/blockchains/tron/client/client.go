package client

import (
	"context"
	"fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/blockchains/tron/client/grpc"
	api_tronpb "fiatless/pkg/proto/tron/api"
	"fiatless/pkg/proto/tron/core"
	"fmt"

	"github.com/shopspring/decimal"
)

type Tron struct {
	grpcClient *grpc.TronClient
}

func NewTron(grpcClient *grpc.TronClient) *Tron {
	return &Tron{grpcClient: grpcClient}
}

func (t *Tron) GetRawClient() api_tronpb.WalletClient {
	return t.grpcClient.GetRawClient()
}

func (t *Tron) GetAccount(addr string) (*core.Account, error) {
	tronAddress, err := address.NewTronAddressFromBase58(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid tron address: %w", err)
	}
	return t.grpcClient.GetAccount(context.Background(), &core.Account{Address: tronAddress.Bytes()})
}

func (t *Tron) GetAccountBalance(addr string) (decimal.Decimal, error) {
	account, err := t.GetAccount(addr)
	if err != nil {
		return decimal.Zero, err
	}
	if account == nil {
		return decimal.Zero, nil
	}
	return decimal.NewFromInt(account.Balance).Shift(-6), nil
}
