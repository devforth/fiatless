package evmsweep

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"

	trongrpc "fiatless/pkg/blockchains/tron/client/grpc"
	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"
)

// hangingTronNode answers TriggerContract only once the RPC's context ends, and records that it did.
type hangingTronNode struct {
	api_tronpb.UnimplementedWalletServer
	released chan error
}

func (n *hangingTronNode) TriggerConstantContract(
	ctx context.Context, _ *core_tronpb.TriggerSmartContract,
) (*api_tronpb.TransactionExtention, error) {
	<-ctx.Done()
	n.released <- ctx.Err()
	return nil, ctx.Err()
}

// A cancelled sweep context must abort the RPC itself, not only the wait for it.
func TestTronSweepNodeCancellationReachesTheNode(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the Tron node: %v", err)
	}
	node := &hangingTronNode{released: make(chan error, 1)}
	server := grpc.NewServer()
	api_tronpb.RegisterWalletServer(server, node)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	client, err := trongrpc.NewTronClient(listener.Addr().String(), 100, false, "", "")
	if err != nil {
		t.Fatalf("dial the Tron node: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	sweepNode, err := NewTronSweepNode(client)
	if err != nil {
		t.Fatalf("build the sweep node: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = sweepNode.EstimateEnergyAtHead(ctx,
		"TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf", "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		[]byte{0xa9, 0x05, 0x9c, 0xbb})
	var boundary *TronSweepRPCError
	if !errors.As(err, &boundary) {
		t.Fatalf("a cancelled estimate returned %v, want a TronSweepRPCError", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("the estimate outlived its 200ms context by %v", elapsed)
	}

	select {
	case <-node.released:
	case <-time.After(2 * time.Second):
		t.Fatal("the node never saw the cancellation: the sweep's deadline " +
			"stopped at the client and the RPC ran on without a caller")
	}
}
