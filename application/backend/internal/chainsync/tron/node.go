package tron

import (
	"context"

	trongrpc "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/grpc"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
)

// Uses the error-returning calls: a swallowed RPC error looks exactly like an empty block.
type NodeRPC struct {
	client *trongrpc.TronClient
}

func NewNodeRPC(client *trongrpc.TronClient) *NodeRPC {
	return &NodeRPC{client: client}
}

func (n *NodeRPC) GetNowBlock(ctx context.Context) (*api.BlockExtention, error) {
	return n.client.CanonicalNowBlock(ctx)
}

func (n *NodeRPC) GetBlockByNum(ctx context.Context, number int64) (*api.BlockExtention, error) {
	return n.client.CanonicalBlockByNum(ctx, number)
}

func (n *NodeRPC) GetTransactionInfoByBlockNum(
	ctx context.Context, number int64,
) ([]*core.TransactionInfo, error) {
	return n.client.CanonicalTransactionInfoByBlockNum(ctx, number)
}

func (n *NodeRPC) GetBlockRange(ctx context.Context, from, to int64) ([]*api.BlockExtention, error) {
	return n.client.CanonicalBlockRange(ctx, from, to)
}

func (n *NodeRPC) GetTransactionInfoByID(ctx context.Context, id []byte) (*core.TransactionInfo, error) {
	return n.client.CanonicalTransactionInfoByID(ctx, id)
}

var (
	_ RPC      = (*NodeRPC)(nil)
	_ RangeRPC = (*NodeRPC)(nil)
)
