package client

import (
	"context"
	"fiatless/pkg/blockchains/solana/address"

	"fmt"

	models "fiatless/pkg/blockchains/solana/models"

	solana_go "github.com/gagliardetto/solana-go"
	solana_rpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/shopspring/decimal"
)

type Solana struct {
	rpcClient *solana_rpc.Client
}

func NewSolana(rpcClient *solana_rpc.Client) *Solana {
	return &Solana{rpcClient: rpcClient}
}

func (c *Solana) RPC() *solana_rpc.Client { return c.rpcClient }

func (c *Solana) GetBalance(ctx context.Context, addr address.SolanaAddress) (uint64, error) {
	pub, err := solana_go.PublicKeyFromBase58(addr.String())
	if err != nil {
		return 0, fmt.Errorf("invalid address: %w", err)
	}
	out, err := c.rpcClient.GetBalance(ctx, pub, solana_rpc.CommitmentConfirmed)
	if err != nil {
		return 0, fmt.Errorf("getBalance: %w", err)
	}
	return uint64(out.Value), nil
}

func (c *Solana) LamportsToSOL(lamports uint64) decimal.Decimal {
	return decimal.NewFromInt(int64(lamports)).Shift(-int32(models.SolanaDecimals))
}
