package grpc

import (
	"context"
	"net"
	"testing"
	"time"

	"fiatless/internal/testutil"
	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"

	"google.golang.org/grpc"
)

type headNode struct {
	api_tronpb.UnimplementedWalletServer
}

func (headNode) GetNowBlock2(context.Context, *api_tronpb.EmptyMessage) (*api_tronpb.BlockExtention, error) {
	return &api_tronpb.BlockExtention{BlockHeader: &core_tronpb.BlockHeader{
		RawData: &core_tronpb.BlockHeaderRaw{Number: 71_248_822},
	}}, nil
}

// grpc-go's default policy, as java-tron's grpc-java: a ping sooner than 5 minutes after the last is a strike.
func tronNode(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	api_tronpb.RegisterWalletServer(server, headNode{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String()
}

func headReader(t *testing.T, address string) func(context.Context) error {
	t.Helper()
	client, err := NewTronClient(address, 0, false, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return func(ctx context.Context) error {
		_, err := client.CanonicalNowBlock(ctx)
		return err
	}
}

// The scanner, payouts and sweeps all call the node through this client.
func TestATronNodeConnectionThatStopsAnsweringIsReplacedWithinTheBound(t *testing.T) {
	t.Parallel()
	proxy := testutil.NewBlackhole(t, tronNode(t))
	proxy.RequireRecovery(t, 2*time.Second, headReader(t, proxy.Addr))
}

// Each call after a quiet spell pings; a server that answers in between counts no strike, so the channel stays.
func TestATronChannelQuietBetweenCallsKeepsItsConnection(t *testing.T) {
	t.Parallel()
	proxy := testutil.NewBlackhole(t, tronNode(t))
	call := headReader(t, proxy.Addr)
	for i := range 3 {
		if i > 0 {
			time.Sleep(16 * time.Second)
		}
		if err := call(t.Context()); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	if proxy.Dials() != 1 {
		t.Fatalf("3 calls with quiet spells between them dialled %d connections, want 1", proxy.Dials())
	}
}
