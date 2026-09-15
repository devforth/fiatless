package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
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

// NewRPC builds the Solana JSON-RPC client: a bounded response body, the
// caller's own rate limit, and errors that never carry the endpoint's key.
// Each lane composes its own client, so the rate limit is per client, not per
// process.
func NewRPC(endpoint string, requestsPerSecond float64) *solana_rpc.Client {
	httpClient := &http.Client{
		Timeout:   requestTimeout,
		Transport: &boundedTransport{next: http.DefaultTransport},
	}
	client := jsonrpc.NewClientWithOpts(endpoint, &jsonrpc.RPCClientOpts{HTTPClient: httpClient})
	guarded := &guardedRPC{client: client}
	if requestsPerSecond > 0 {
		// Burst size 1, as the HTTP and gRPC transports.
		guarded.limiter = rate.NewLimiter(rate.Limit(requestsPerSecond), 1)
	}
	return solana_rpc.NewWithCustomRPCClient(guarded)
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

// guardedRPC is solana-go's own rate-limiting shape, reimplemented because its
// constructor hardcodes an unbounded HTTP client, plus the redaction: every
// keyed provider puts the key in the URL (a query parameter, or the path), and
// solana-go prints the request URL inside every transport and status error, as
// net/http does in its own. Those errors reach the log and task_health.
type guardedRPC struct {
	client  jsonrpc.RPCClient
	limiter *rate.Limiter
}

// endpointPattern matches a URL inside an error text; the only URLs a node
// client's errors carry are the endpoint's.
var endpointPattern = regexp.MustCompile(`https?://[^\s"'()]+`)

// redact keeps an error's type and cause reachable and cuts every URL in its
// text down to scheme and host: what an operator needs to name the provider,
// and nothing a provider treats as a credential.
func redact(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	redacted := endpointPattern.ReplaceAllStringFunc(text, func(raw string) string {
		parsed, parseErr := url.Parse(raw)
		if parseErr != nil || parsed.Host == "" {
			return "<endpoint>"
		}
		return parsed.Scheme + "://" + parsed.Host
	})
	if redacted == text {
		return err
	}
	return &redactedError{cause: err, text: redacted}
}

type redactedError struct {
	cause error
	text  string
}

func (e *redactedError) Error() string { return e.text }
func (e *redactedError) Unwrap() error { return e.cause }

// wait takes the caller's turn under the request's own context, the way the
// HTTP and gRPC transports do: a cancelled lane leaves the queue at once.
func (r *guardedRPC) wait(ctx context.Context) error {
	if r.limiter == nil {
		return nil
	}
	if err := r.limiter.Wait(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("rate limit error waiting for token: %w", err)
	}
	return nil
}

func (r *guardedRPC) CallForInto(
	ctx context.Context, out any, method string, params []any,
) error {
	if err := r.wait(ctx); err != nil {
		return err
	}
	return redact(r.client.CallForInto(ctx, &out, method, params))
}

func (r *guardedRPC) CallWithCallback(
	ctx context.Context, method string, params []any,
	callback func(*http.Request, *http.Response) error,
) error {
	if err := r.wait(ctx); err != nil {
		return err
	}
	return redact(r.client.CallWithCallback(ctx, method, params, callback))
}

func (r *guardedRPC) CallBatch(
	ctx context.Context, requests jsonrpc.RPCRequests,
) (jsonrpc.RPCResponses, error) {
	if err := r.wait(ctx); err != nil {
		return nil, err
	}
	responses, err := r.client.CallBatch(ctx, requests)
	return responses, redact(err)
}
