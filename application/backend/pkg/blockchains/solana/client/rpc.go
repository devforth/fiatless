package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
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

// dumpPattern matches one whole spew rendering of a jsonrpc.RPCError.
//
// solana-go defines `RPCError.Error()` as `spew.Sdump(e)` (jsonrpc.go:237), so
// a node refusal arrives as six lines of Go syntax opening with the error's own
// pointer address. `(?s)` because the dump spans newlines, and the inner match
// is lazy so two refusals joined in one text stay two matches.
var dumpPattern = regexp.MustCompile(`(?s)\(\*jsonrpc\.RPCError\)\(0x[0-9a-f]+\)\(\{(.*?)\n\}\)\n?`)

var (
	dumpCode    = regexp.MustCompile(`Code: \(int\) (-?\d+)`)
	dumpMessage = regexp.MustCompile(`Message: \(string\) \(len=\d+\) "((?:[^"\\]|\\.)*)"`)
	dumpData    = regexp.MustCompile(`(?s)Data: (.*)$`)
	whitespace  = regexp.MustCompile(`\s+`)
)

// compactDumps rewrites every spew rendering in a text as one line.
//
// Parsed out of the TEXT rather than off the error with errors.As, because by
// the time an error reaches a log it is usually wrapped, and a lane that reads
// two slots reports both refusals joined in one message — errors.As would find
// only the first of them.
//
// The code and the message are the content and both are kept. Data is kept when
// the node sent any: on -32015 it carries the block's actual transaction
// version, which is the number that says what the caller should have declared,
// so dropping it would turn a diagnosis into a symptom.
func compactDumps(text string) string {
	return dumpPattern.ReplaceAllStringFunc(text, func(dump string) string {
		body := dumpPattern.FindStringSubmatch(dump)[1]
		code, message := "unknown", ""
		if found := dumpCode.FindStringSubmatch(body); found != nil {
			code = found[1]
		}
		if found := dumpMessage.FindStringSubmatch(body); found != nil {
			message = found[1]
		}
		compact := "rpc error " + code
		if message != "" {
			compact += ": " + message
		}
		if found := dumpData.FindStringSubmatch(body); found != nil {
			data := strings.TrimSpace(whitespace.ReplaceAllString(found[1], " "))
			if data != "" && data != "(interface {}) <nil>" {
				compact += " (data: " + data + ")"
			}
		}
		return compact
	})
}

// redact keeps an error's type and cause reachable and cuts every URL in its
// text down to scheme and host: what an operator needs to name the provider,
// and nothing a provider treats as a credential.
func redact(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	redacted := compactDumps(text)
	redacted = endpointPattern.ReplaceAllStringFunc(redacted, func(raw string) string {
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

// refusalRetries is how many extra attempts a "slow down" answer buys. Small
// on purpose: the retry spends the scan step's own time budget, and a node that
// is genuinely over quota must still surface as a failure so the lane's health
// signal tells an operator to raise the limit or change the node.
const refusalRetries = 2

// refusalBackoff is the pause before each retry. Short for the same reason:
// two attempts cost 300ms of a 45s drain, where the alternative costs the
// whole 45s.
var refusalBackoff = [refusalRetries]time.Duration{100 * time.Millisecond, 200 * time.Millisecond}

// refused reports the node asking the caller to slow down.
//
// Keyed on the STATUS, never on the message. Two providers answering the same
// 429 reach this package in two different shapes: one as a jsonrpc.RPCError
// with Code 429 and a JSON body, the other as a jsonrpc.HTTPError with an
// empty body ("could not decode body to rpc response: EOF"). Matching on text
// would work for whichever provider it was written against and quietly fail
// for the next one, which is the whole problem this function exists to avoid.
func refused(err error) bool {
	var httpErr *jsonrpc.HTTPError
	if errors.As(err, &httpErr) && httpErr.Code == http.StatusTooManyRequests {
		return true
	}
	var rpcErr *jsonrpc.RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == http.StatusTooManyRequests
}

// attempt runs one call, retrying a bounded number of times while the node is
// refusing and the caller still has time.
//
// WHY THIS IS HERE AND NOT IN THE SCANNER: a refusal is a property of the node,
// not of the work. Today one 429 in Heads() becomes an error that
// scan.RunOnce turns into fail(), and scan/drain.go does not absorb it, so the
// rest of the drain budget is forfeited — measured on devnet 2026-09-17 as 782
// failures in 1424 runs, advancing 1.9 slots per drain against a 250-step
// budget. fail() also sets scanner_stale, which internal/solanaoutbound
// requires FALSE, so a transient refusal from the node also stopped payouts
// from a solvent treasury. Absorbing it at the boundary that knows what a 429
// means keeps both of those out of the lane.
func (r *guardedRPC) attempt(ctx context.Context, call func() error) error {
	var err error
	for try := 0; ; try++ {
		if waitErr := r.wait(ctx); waitErr != nil {
			return waitErr
		}
		err = call()
		if !refused(err) || try >= refusalRetries {
			return err
		}
		// The caller's deadline wins: a retry must never outlive the step, or a
		// node failure is reported after the scanner already lost its lease.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(refusalBackoff[try]):
		}
	}
}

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
	return redact(r.attempt(ctx, func() error {
		return r.client.CallForInto(ctx, &out, method, params)
	}))
}

// CallWithCallback is deliberately NOT retried: the callback may already have
// consumed the response body by the time the error surfaces, and running it
// twice for one logical call is a worse failure than losing the step.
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
	var responses jsonrpc.RPCResponses
	err := r.attempt(ctx, func() error {
		var callErr error
		responses, callErr = r.client.CallBatch(ctx, requests)
		return callErr
	})
	return responses, redact(err)
}
