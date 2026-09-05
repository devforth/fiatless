package tron

import (
	"context"

	trongrpc "fiatless/pkg/blockchains/tron/client/grpc"
	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"
)

// NodeRPC adapts the deployment's Tron gRPC client to the scanner's RPC
// boundary through the error-returning calls: a swallowed RPC error looks
// exactly like an empty block.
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

// NodeRPC must satisfy the scanner's source boundary.
var _ RPC = (*NodeRPC)(nil)
