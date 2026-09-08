package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	solana_rpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
	"golang.org/x/time/rate"
)

// MaximumResponseBytes bounds one Solana JSON-RPC response body. solana-go's
// own constructors read the body with no ceiling, so an endless answer would
// be buffered until the process dies. The limit matches the Tronscan and
// Etherscan clients; a real getBlock for a full slot is a few megabytes.
const MaximumResponseBytes = 32 << 20

// requestTimeout matches solana-go's own default. Stated here because this
// package builds the HTTP client rather than inheriting theirs.
const requestTimeout = 5 * time.Minute

// NewRPC builds the Solana JSON-RPC client: a bounded response body and the
// caller's own rate limit. Each lane composes its own client, so the rate
// limit is per client, not per process.
func NewRPC(endpoint string, requestsPerSecond float64) *solana_rpc.Client {
	httpClient := &http.Client{
		Timeout:   requestTimeout,
		Transport: &boundedTransport{next: http.DefaultTransport},
	}
	client := jsonrpc.NewClientWithOpts(endpoint, &jsonrpc.RPCClientOpts{HTTPClient: httpClient})
	if requestsPerSecond <= 0 {
		return solana_rpc.NewWithCustomRPCClient(client)
	}
	return solana_rpc.NewWithCustomRPCClient(&rateLimitedRPC{
		client: client,
		// Burst size 1, as the HTTP and gRPC transports.
		limiter: rate.NewLimiter(rate.Limit(requestsPerSecond), 1),
	})
}

// boundedTransport refuses a body past the ceiling rather than truncating it:
// a truncated JSON body would look like a malformed node.
type boundedTransport struct{ next http.RoundTripper }

func (t *boundedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.next.RoundTrip(request)
	if err != nil || response == nil || response.Body == nil {
		return response, err
	}
	response.Body = &boundedBody{inner: response.Body, remaining: MaximumResponseBytes}
	return response, nil
}

type boundedBody struct {
	inner     io.ReadCloser
	remaining int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, fmt.Errorf(
			"Solana node response exceeded %d bytes", MaximumResponseBytes)
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	read, err := b.inner.Read(p)
	b.remaining -= int64(read)
	return read, err
}

func (b *boundedBody) Close() error { return b.inner.Close() }

// rateLimitedRPC is solana-go's own rate-limiting shape, reimplemented only
// because its constructor hardcodes an unbounded HTTP client.
type rateLimitedRPC struct {
	client  jsonrpc.RPCClient
	limiter *rate.Limiter
}

// wait takes the caller's turn under the request's own context, the way the
// HTTP and gRPC transports do: a cancelled lane leaves the queue at once.
func (r *rateLimitedRPC) wait(ctx context.Context) error {
	if err := r.limiter.Wait(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("rate limit error waiting for token: %w", err)
	}
	return nil
}

func (r *rateLimitedRPC) CallForInto(
	ctx context.Context, out any, method string, params []any,
) error {
	if err := r.wait(ctx); err != nil {
		return err
	}
	return r.client.CallForInto(ctx, &out, method, params)
}

func (r *rateLimitedRPC) CallWithCallback(
	ctx context.Context, method string, params []any,
	callback func(*http.Request, *http.Response) error,
) error {
	if err := r.wait(ctx); err != nil {
		return err
	}
	return r.client.CallWithCallback(ctx, method, params, callback)
}

func (r *rateLimitedRPC) CallBatch(
	ctx context.Context, requests jsonrpc.RPCRequests,
) (jsonrpc.RPCResponses, error) {
	if err := r.wait(ctx); err != nil {
		return nil, err
	}
	return r.client.CallBatch(ctx, requests)
}
