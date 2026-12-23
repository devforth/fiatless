package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	solana_rpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
	"golang.org/x/time/rate"
)

// solana-go reads bodies with no ceiling. A full getBlock can pass 32 MiB within the cluster's
// compute limits; one past this is a broken node or proxy.
const MaximumResponseBytes = 256 << 20

const requestTimeout = 5 * time.Minute

var ErrResponseTooLarge = errors.New("Solana node response exceeded the size this client reads")

// The rate limit is per client, and each lane composes its own: getBlock calls at requestsPerSecond, and the other
// methods at requestsPerSecond of their own.
func NewRPC(endpoint string, requestsPerSecond float64) *solana_rpc.Client {
	return newRPC(endpoint, requestsPerSecond, MaximumResponseBytes)
}

func newRPC(endpoint string, requestsPerSecond float64, maximumBytes int64) *solana_rpc.Client {
	httpClient := &http.Client{
		Timeout:       requestTimeout,
		Transport:     &boundedTransport{next: httpclient.DefaultTransport, maximumBytes: maximumBytes},
		CheckRedirect: httpclient.RefuseRedirect,
	}
	client := jsonrpc.NewClientWithOpts(endpoint, &jsonrpc.RPCClientOpts{HTTPClient: httpClient})
	guarded := &guardedRPC{client: client}
	if requestsPerSecond > 0 {
		guarded.blocks.limiter = rate.NewLimiter(rate.Limit(requestsPerSecond), 1)
		guarded.others.limiter = rate.NewLimiter(rate.Limit(requestsPerSecond), 1)
	}
	return solana_rpc.NewWithCustomRPCClient(guarded)
}

// Refuse, never truncate: a truncated JSON body would look like a malformed node.
type boundedTransport struct {
	next         http.RoundTripper
	maximumBytes int64
}

// The call's own record of a refused body: solana-go's decoder reports the refusal as malformed JSON.
type refusalKey struct{}

type streamedKey struct{}

// Streamed marks a call whose answer is read an element at a time, each under the reader's own limit,
// so no ceiling applies to the whole answer.
func Streamed(ctx context.Context) context.Context {
	return context.WithValue(ctx, streamedKey{}, true)
}

func (t *boundedTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.next.RoundTrip(request)
	if err != nil || response == nil {
		return response, err
	}
	if asked, _ := request.Context().Value(retryAfterKey{}).(*atomic.Int64); asked != nil &&
		response.StatusCode == http.StatusTooManyRequests {
		asked.Store(int64(retryAfter(response.Header.Get("Retry-After"), time.Now())))
	}
	if response.Body == nil {
		return response, nil
	}
	if streamed, _ := request.Context().Value(streamedKey{}).(bool); streamed {
		return response, nil
	}
	refused, _ := request.Context().Value(refusalKey{}).(*atomic.Int64)
	response.Body = &boundedBody{
		inner: response.Body, remaining: t.maximumBytes, maximumBytes: t.maximumBytes, refused: refused,
	}
	return response, nil
}

type boundedBody struct {
	inner        io.ReadCloser
	remaining    int64
	maximumBytes int64
	refused      *atomic.Int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		if b.refused != nil {
			b.refused.Store(b.maximumBytes)
		}
		return 0, fmt.Errorf("%w: more than %d bytes", ErrResponseTooLarge, b.maximumBytes)
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	read, err := b.inner.Read(p)
	b.remaining -= int64(read)
	return read, err
}

func (b *boundedBody) Close() error { return b.inner.Close() }

// solana-go's rate limiter, reimplemented because its constructor hardcodes an unbounded client,
// plus redaction: providers put the key in the URL and solana-go prints the URL in its errors.
type guardedRPC struct {
	client jsonrpc.RPCClient
	// Providers cap getBlock per method, so its 429 pauses getBlock alone and never the head reads.
	blocks, others lane
}

// A rate and the node's latest Retry-After for one group of methods.
type lane struct {
	limiter    *rate.Limiter
	background sync.Mutex

	mu sync.Mutex
	// When the latest Retry-After a 429 carried ends.
	pausedUntil time.Time
}

func (r *guardedRPC) lane(method string) *lane {
	if method == "getBlock" {
		return &r.blocks
	}
	return &r.others
}

// Nothing is sent while the node's Retry-After runs: a refused call counts against the provider's quota too.
var ErrNodeAskedToWait = errors.New("the Solana node asked, with a 429's Retry-After, not to be called before")

// A Retry-After past this is a broken proxy's; the client asks again after it.
const maximumRetryAfter = 5 * time.Minute

type retryAfterKey struct{}

// Seconds or an HTTP date; anything else is no pause.
func retryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
		if seconds > int64(maximumRetryAfter/time.Second) {
			return maximumRetryAfter
		}
		return time.Duration(max(seconds, 0)) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil && date.After(now) {
		return min(date.Sub(now), maximumRetryAfter)
	}
	return 0
}

// solana-go's RPCError.Error() is spew.Sdump; lazy, so two joined refusals stay two matches.
var dumpPattern = regexp.MustCompile(`(?s)\(\*jsonrpc\.RPCError\)\(0x[0-9a-f]+\)\(\{(.*?)\n\}\)\n?`)

var (
	dumpCode    = regexp.MustCompile(`Code: \(int\) (-?\d+)`)
	dumpMessage = regexp.MustCompile(`Message: \(string\) \(len=\d+\) "((?:[^"\\]|\\.)*)"`)
	dumpData    = regexp.MustCompile(`(?s)Data: (.*)$`)
	whitespace  = regexp.MustCompile(`\s+`)
)

// Parsed from the text, not errors.As: two joined refusals would yield only the first.
// Data is kept: on -32015 it carries the block's actual transaction version.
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

// Past any honest refusal's dump, a failed transaction's 10,000 bytes of logs included: over the megabytes a node may
// send, the patterns take seconds.
const maxErrorBytes = 32 << 10

// Keeps the error chain; every URL in the text is cut to scheme and host.
func redact(err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	shown := text
	if len(shown) > maxErrorBytes {
		shown = strings.ToValidUTF8(shown[:maxErrorBytes], "") + "… (truncated)"
	}
	redacted := httpclient.RedactURLs(compactDumps(shown))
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

// Small on purpose: retries spend the step's budget, and a node truly over quota must still surface.
const refusalRetries = 2

var refusalBackoff = [refusalRetries]time.Duration{100 * time.Millisecond, 200 * time.Millisecond}

// Keyed on the status, never the text: providers send the same 429 as an RPCError or an empty-body HTTPError.
func refused(err error) bool {
	var httpErr *jsonrpc.HTTPError
	if errors.As(err, &httpErr) && httpErr.Code == http.StatusTooManyRequests {
		return true
	}
	var rpcErr *jsonrpc.RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == http.StatusTooManyRequests
}

// Refused is the node's 429, or a call not sent while its Retry-After runs: neither says anything about a block.
func Refused(err error) bool {
	return refused(err) || errors.Is(err, ErrNodeAskedToWait)
}

// Absorbed here, not in the scanner: a failed step forfeits the drain budget and sets scanner_stale,
// which also stops Solana payouts. A prefetch's refusal is a miss its step reads again, so it is never retried.
func (r *lane) attempt(ctx context.Context, call func(context.Context) error) error {
	background := httpclient.IsBackground(ctx)
	var err error
	for try := 0; ; try++ {
		if waitErr := r.wait(ctx, background); waitErr != nil {
			return waitErr
		}
		asked := new(atomic.Int64)
		err = call(context.WithValue(ctx, retryAfterKey{}, asked))
		if !refused(err) {
			return err
		}
		if pause := time.Duration(asked.Load()); pause > 0 {
			r.mu.Lock()
			if until := time.Now().Add(pause); until.After(r.pausedUntil) {
				r.pausedUntil = until
			}
			r.mu.Unlock()
		}
		if background || try >= refusalRetries {
			return err
		}
		// The caller's deadline wins: a retry outliving the step would report after the scanner lost its lease.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(refusalBackoff[try]):
		}
	}
}

// A token, then the node's Retry-After: the scanner's own reads take a token ahead of all prefetches but one, and a
// prefetch, or a call whose deadline ends first, is not sent while the pause runs.
func (r *lane) wait(ctx context.Context, background bool) error {
	if r.limiter != nil {
		if err := httpclient.AwaitToken(ctx, r.limiter, &r.background); err != nil {
			return err
		}
	}
	r.mu.Lock()
	until := r.pausedUntil
	r.mu.Unlock()
	if !time.Now().Before(until) {
		return nil
	}
	if deadline, bounded := ctx.Deadline(); background || bounded && deadline.Before(until) {
		return fmt.Errorf("%w %s", ErrNodeAskedToWait, until.UTC().Format(time.RFC3339))
	}
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Every call path keeps this record: solana-go's decoder, and a callback's, reports the refusal as malformed JSON.
func withRefusal(ctx context.Context, method string, call func(context.Context) error) error {
	refused := new(atomic.Int64)
	err := call(context.WithValue(ctx, refusalKey{}, refused))
	if limit := refused.Load(); limit > 0 {
		return errors.Join(fmt.Errorf("%w: %s answered with more than %d MiB", ErrResponseTooLarge,
			method, limit>>20), err)
	}
	return err
}

func (r *guardedRPC) CallForInto(
	ctx context.Context, out any, method string, params []any,
) error {
	return redact(r.lane(method).attempt(ctx, func(ctx context.Context) error {
		return withRefusal(ctx, method, func(ctx context.Context) error {
			return r.client.CallForInto(ctx, &out, method, params)
		})
	}))
}

// Retried only on a 429, which a callback must return before it reads the answer, so nothing runs twice.
func (r *guardedRPC) CallWithCallback(
	ctx context.Context, method string, params []any,
	callback func(*http.Request, *http.Response) error,
) error {
	return redact(r.lane(method).attempt(ctx, func(ctx context.Context) error {
		return withRefusal(ctx, method, func(ctx context.Context) error {
			return r.client.CallWithCallback(ctx, method, params, callback)
		})
	}))
}

func (r *guardedRPC) CallBatch(
	ctx context.Context, requests jsonrpc.RPCRequests,
) (jsonrpc.RPCResponses, error) {
	var responses jsonrpc.RPCResponses
	err := r.others.attempt(ctx, func(ctx context.Context) error {
		return withRefusal(ctx, "a batch", func(ctx context.Context) error {
			var callErr error
			responses, callErr = r.client.CallBatch(ctx, requests)
			return callErr
		})
	})
	return responses, redact(err)
}
