package grpc

import (
	"context"
	"net"
	"testing"

	api_tronpb "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// An empty header is TronGrid's; another provider's name carries the key alone.
func TestAPIKeyInterceptorAttachesHeader(t *testing.T) {
	for _, tc := range []struct{ header, sentAs string }{
		{"", DefaultAPIKeyHeader},
		{"x-token", "x-token"},
	} {
		var seen metadata.MD
		invoker := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
			seen, _ = metadata.FromOutgoingContext(ctx)
			return nil
		}

		interceptor := APIKeyInterceptor(tc.header, "secret-key")
		if err := interceptor(context.Background(), "/x", nil, nil, nil, invoker); err != nil {
			t.Fatalf("interceptor: %v", err)
		}

		if got := seen.Get(tc.sentAs); len(got) != 1 || got[0] != "secret-key" || seen.Len() != 1 {
			t.Fatalf("header %q: metadata %v, want only %s = [secret-key]", tc.header, seen, tc.sentAs)
		}
	}
}

type keySpy struct {
	api_tronpb.UnimplementedWalletServer
	seen chan metadata.MD
}

func (s *keySpy) GetNowBlock2(ctx context.Context, _ *api_tronpb.EmptyMessage) (*api_tronpb.BlockExtention, error) {
	incoming, _ := metadata.FromIncomingContext(ctx)
	s.seen <- incoming
	return &api_tronpb.BlockExtention{}, nil
}

// On the wire: the node sees the key under the header the client was given, and only there.
func TestTheClientSendsTheKeyUnderItsHeader(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	spy := &keySpy{seen: make(chan metadata.MD, 1)}
	server := grpc.NewServer()
	api_tronpb.RegisterWalletServer(server, spy)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	client, err := NewTronClient(listener.Addr().String(), 0, false, "x-token", "key-1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.GetRawClient().GetNowBlock2(context.Background(), &api_tronpb.EmptyMessage{}); err != nil {
		t.Fatal(err)
	}
	seen := <-spy.seen
	if got := seen.Get("x-token"); len(got) != 1 || got[0] != "key-1" || len(seen.Get("tron-pro-api-key")) != 0 {
		t.Fatalf("the node saw %v, want key-1 under x-token alone", seen)
	}
}

func TestAPIKeyInterceptorPreservesExistingMetadata(t *testing.T) {
	var seen metadata.MD
	invoker := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
		seen, _ = metadata.FromOutgoingContext(ctx)
		return nil
	}

	ctx := metadata.AppendToOutgoingContext(context.Background(), "existing", "value")
	interceptor := APIKeyInterceptor("", "secret-key")
	if err := interceptor(ctx, "/x", nil, nil, nil, invoker); err != nil {
		t.Fatalf("interceptor: %v", err)
	}

	if got := seen.Get("existing"); len(got) != 1 || got[0] != "value" {
		t.Fatalf("existing metadata lost: %v", got)
	}
	if got := seen.Get(DefaultAPIKeyHeader); len(got) != 1 || got[0] != "secret-key" {
		t.Fatalf("api key header = %v", got)
	}
}
