package tronoutbound

import (
	"context"
	"errors"
	"fmt"

	trongrpc "fiatless/pkg/blockchains/tron/client/grpc"
	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"

	"google.golang.org/protobuf/proto"
)

type NodeRPC struct {
	client *trongrpc.TronClient
}

func NewNodeRPC(client *trongrpc.TronClient) *NodeRPC {
	return &NodeRPC{client: client}
}

func (n *NodeRPC) NowBlock(ctx context.Context) (*api.BlockExtention, error) {
	if n == nil || n.client == nil {
		return nil, errors.New("Tron node client is not connected")
	}
	return n.client.CanonicalNowBlock(ctx)
}

// A transport error is not a rejection: the request may have reached a node.
func (n *NodeRPC) BroadcastRaw(
	ctx context.Context,
	wire []byte,
) (bool, string, error) {
	if n == nil || n.client == nil {
		return false, "", errors.New("Tron node client is not connected")
	}
	if len(wire) == 0 {
		return false, "", errors.New("refusing to broadcast empty Tron bytes")
	}
	var transaction core.Transaction
	if err := proto.Unmarshal(wire, &transaction); err != nil {
		return false, "", fmt.Errorf("decode persisted Tron bytes: %w", err)
	}
	if len(transaction.Signature) == 0 {
		return false, "", errors.New("refusing to broadcast an unsigned Tron transaction")
	}

	result, err := n.client.BroadcastTransaction(ctx, &transaction)
	if err != nil {
		return false, "", fmt.Errorf("broadcast Tron transaction: %w", err)
	}
	if result == nil {
		return false, "", errors.New("Tron node returned no broadcast result")
	}
	if result.Result {
		return true, result.Code.String(), nil
	}
	// A definite refusal; only the node's code is kept, never its message.
	return false, result.Code.String(), nil
}

var _ Node = (*NodeRPC)(nil)
