package grpc

import (
	"context"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// TestAPIKeyInterceptorAttachesHeader verifies the interceptor puts the key on
// the outgoing gRPC metadata under TRON-PRO-API-KEY, which is what TronGrid
// authenticates against.
func TestAPIKeyInterceptorAttachesHeader(t *testing.T) {
	var seen metadata.MD
	invoker := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
		seen, _ = metadata.FromOutgoingContext(ctx)
		return nil
	}

	interceptor := apiKeyInterceptor("secret-key")
	if err := interceptor(context.Background(), "/x", nil, nil, nil, invoker); err != nil {
		t.Fatalf("interceptor: %v", err)
	}

	got := seen.Get(apiKeyHeader)
	if len(got) != 1 || got[0] != "secret-key" {
		t.Fatalf("%s header = %v, want [secret-key]", apiKeyHeader, got)
	}
}

// TestAPIKeyInterceptorPreservesExistingMetadata ensures the key is appended,
// not substituted for, any metadata a caller already set on the context.
func TestAPIKeyInterceptorPreservesExistingMetadata(t *testing.T) {
	var seen metadata.MD
	invoker := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
		seen, _ = metadata.FromOutgoingContext(ctx)
		return nil
	}

	ctx := metadata.AppendToOutgoingContext(context.Background(), "existing", "value")
	interceptor := apiKeyInterceptor("secret-key")
	if err := interceptor(ctx, "/x", nil, nil, nil, invoker); err != nil {
		t.Fatalf("interceptor: %v", err)
	}

	if got := seen.Get("existing"); len(got) != 1 || got[0] != "value" {
		t.Fatalf("existing metadata lost: %v", got)
	}
	if got := seen.Get(apiKeyHeader); len(got) != 1 || got[0] != "secret-key" {
		t.Fatalf("api key header = %v", got)
	}
}
