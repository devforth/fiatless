package evmsweep

import (
	"context"
	"math/big"

	"fiatless/internal/tronoutbound"
	trongrpc "fiatless/pkg/blockchains/tron/client/grpc"
)

// No block-hash parameter: Tron serves no historical state, so the node balance is only a head cross-check.
type TronSweepRPC interface {
	NetworkReference(context.Context) (string, error)
	AccountBalanceAtHead(context.Context, string) (*big.Int, error)
	TRC20BalanceAtHead(ctx context.Context, contract, holder string) (*big.Int, error)
	EstimateEnergyAtHead(ctx context.Context, owner, contract string, data []byte) (tronoutbound.Energy, error)
	// The token's dynamic energy factor this maintenance period, in 1/10000.
	EnergyFactorAtHead(ctx context.Context, contract string) (int64, error)
	// The node's head: only its height is read, to bound the scanner's lag; the scanner names the reference block.
	ReferenceBlockAtHead(context.Context) (tronoutbound.ReferenceBlock, error)
	FeePricesAtHead(context.Context) (TronFeePrices, error)
}

// The payout lane prices its fee limit from the same reading.
type TronFeePrices = tronoutbound.FeePrices

// The read-only node, moved to tronoutbound: the payout lane and the sweep planner read through it.
type (
	TronSweepNode     = tronoutbound.ReadNode
	TronSweepRPCError = tronoutbound.ReadError
)

func NewTronSweepNode(client *trongrpc.TronClient) (*TronSweepNode, error) {
	return tronoutbound.NewReadNode(client)
}
