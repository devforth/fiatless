package client

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	solana_rpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
	"go.uber.org/ratelimit"
)

// MaximumResponseBytes bounds one Solana JSON-RPC response body.
//
// solana-go's own constructors read the body with no ceiling, so a node that
// answers getSignaturesForAddress or getBlock with an endless stream — a
// compromised endpoint, a proxy returning a log file, a provider bug — is
// buffered into memory until the process dies. Every other provider client in
// this repository already bounds its body; the Solana node was the exception,
// and it is the one client the scanner, the history lane, the withdrawal lane
// and the consolidation lane all speak through.
//
// The limit matches the Tronscan and Etherscan clients. A real getBlock for a
// full Solana slot is a few megabytes.
const MaximumResponseBytes = 32 << 20

// requestTimeout matches solana-go's own default. Stated here because this
// package builds the HTTP client rather than inheriting theirs.
const requestTimeout = 5 * time.Minute

// NewRPC builds the Solana JSON-RPC client this deployment uses: a bounded
// response body, and the caller's own rate limit when one is configured.
//
// Each lane composes its own client on purpose — a balance read queued behind a
// backlog of slot reads is a plan quoted against a stale observation — so the
// rate limit is per client, not per process.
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
		client:  client,
		limiter: ratelimit.New(int(math.Ceil(requestsPerSecond))),
	})
}

// boundedTransport caps every response body. It refuses past the ceiling rather
// than truncating: a truncated JSON body fails to parse with an error that
// looks like a malformed node, and the difference between "this node is broken"
// and "this node is answering with more data than we will ever accept" is one
// an operator needs.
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
	limiter ratelimit.Limiter
}

func (r *rateLimitedRPC) CallForInto(
	ctx context.Context, out any, method string, params []any,
) error {
	r.limiter.Take()
	return r.client.CallForInto(ctx, &out, method, params)
}

func (r *rateLimitedRPC) CallWithCallback(
	ctx context.Context, method string, params []any,
	callback func(*http.Request, *http.Response) error,
) error {
	r.limiter.Take()
	return r.client.CallWithCallback(ctx, method, params, callback)
}

func (r *rateLimitedRPC) CallBatch(
	ctx context.Context, requests jsonrpc.RPCRequests,
) (jsonrpc.RPCResponses, error) {
	r.limiter.Take()
	return r.client.CallBatch(ctx, requests)
}
