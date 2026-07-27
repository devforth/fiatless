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

// NodeRPC adapts the deployment's Tron gRPC client to this lane's Node
// boundary.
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

// BroadcastRaw sends the exact persisted bytes.
//
// The distinction it draws is the important one. A node that answers with a
// definite failure is a rejection: nothing was accepted, and the transaction
// can be abandoned. A transport error is not — the request may well have
// reached a node — so it becomes an error, which the worker records as an
// unknown outcome rather than as a failure.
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
		// Refusing here is safe: bytes this process cannot even parse were
		// never going to be a valid transaction.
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
	// A definite refusal from the node. The safe code carries the node's own
	// classification; the message is deliberately not stored.
	return false, result.Code.String(), nil
}

var _ Node = (*NodeRPC)(nil)
