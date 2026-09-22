package evmsweep

import (
	"context"
	"net"
	"strings"
	"testing"

	"google.golang.org/grpc"

	trongrpc "fiatless/pkg/blockchains/tron/client/grpc"
	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"
)

// Like java-tron: TriggerContract only builds the transaction and reports no energy;
// TriggerConstantContract executes the call and reports the energy it used.
type simulatingTronNode struct {
	api_tronpb.UnimplementedWalletServer
	built, simulated int
}

func trueWord() []byte {
	word := make([]byte, 32)
	word[31] = 1
	return word
}

func (n *simulatingTronNode) TriggerContract(
	context.Context, *core_tronpb.TriggerSmartContract,
) (*api_tronpb.TransactionExtention, error) {
	n.built++
	return &api_tronpb.TransactionExtention{
		Transaction: &core_tronpb.Transaction{}, Result: &api_tronpb.Return{Result: true},
	}, nil
}

func (n *simulatingTronNode) TriggerConstantContract(
	context.Context, *core_tronpb.TriggerSmartContract,
) (*api_tronpb.TransactionExtention, error) {
	n.simulated++
	return &api_tronpb.TransactionExtention{
		Transaction: &core_tronpb.Transaction{}, Result: &api_tronpb.Return{Result: true},
		ConstantResult: [][]byte{trueWord()}, EnergyUsed: 13045,
	}, nil
}

func serveTronNode(t *testing.T, node api_tronpb.WalletServer) *TronSweepNode {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for the Tron node: %v", err)
	}
	server := grpc.NewServer()
	api_tronpb.RegisterWalletServer(server, node)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	client, err := trongrpc.NewTronClient(listener.Addr().String(), 100, false, "")
	if err != nil {
		t.Fatalf("dial the Tron node: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	sweepNode, err := NewTronSweepNode(client)
	if err != nil {
		t.Fatalf("build the sweep node: %v", err)
	}
	return sweepNode
}

func TestEnergyEstimateSimulatesTheCallInsteadOfBuildingIt(t *testing.T) {
	node := &simulatingTronNode{}
	sweepNode := serveTronNode(t, node)
	energy, err := sweepNode.EstimateEnergyAtHead(context.Background(),
		"TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf", "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		[]byte{0xa9, 0x05, 0x9c, 0xbb})
	if err != nil {
		t.Fatalf("estimate: %v", err)
	}
	if energy != 13045 {
		t.Fatalf("energy = %d, want the 13045 the simulation used", energy)
	}
	if node.simulated != 1 || node.built != 0 {
		t.Fatalf("the estimate simulated %d time(s) and built %d transaction(s); an estimate must only simulate",
			node.simulated, node.built)
	}
}

func TestTRC20BalanceReadsThroughTheConstantCallToo(t *testing.T) {
	node := &simulatingTronNode{}
	sweepNode := serveTronNode(t, node)
	if _, err := sweepNode.TRC20BalanceAtHead(context.Background(),
		"TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"); err != nil &&
		!strings.Contains(err.Error(), "word") {
		t.Fatalf("balance read: %v", err)
	}
	if node.built != 0 {
		t.Fatalf("the balance read built %d transaction(s)", node.built)
	}
}
