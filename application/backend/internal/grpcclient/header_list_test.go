package grpcclient

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
)

// grpc-go reads a server's header list up to 16 MiB by default, whatever the message limit: a node's answer is held
// to the HTTP clients' header bound instead.
func TestAHeaderListPastTheLimitIsRefused(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	size := 0
	var contentType []string
	server.RegisterService(&grpc.ServiceDesc{ServiceName: "test.Node", HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{{MethodName: "Answer", Handler: func(_ any, ctx context.Context,
			decode func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			if err := decode(&emptypb.Empty{}); err != nil {
				return nil, err
			}
			incoming, _ := metadata.FromIncomingContext(ctx)
			contentType = incoming.Get("content-type")
			_ = grpc.SetHeader(ctx, metadata.Pairs("x-padding", strings.Repeat("a", size)))
			return &emptypb.Empty{}, nil
		}}}}, struct{}{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	for _, size = range []int{httpclient.MaxResponseHeaderBytes / 2, httpclient.MaxResponseHeaderBytes * 4} {
		err := conn.Invoke(context.Background(), "/test.Node/Answer", &emptypb.Empty{}, &emptypb.Empty{})
		if (err != nil) != (size > httpclient.MaxResponseHeaderBytes) {
			t.Fatalf("a %d-byte header list = %v", size, err)
		}
	}
	// The bounding codec leaves the call's content-type as the default codec's.
	if len(contentType) != 1 || contentType[0] != "application/grpc" {
		t.Fatalf("calls went out as content-type %v, want application/grpc", contentType)
	}
}
