package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	solanago "github.com/gagliardetto/solana-go"
	solana_rpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

func TestBoundedBodyRefusesPastTheCeiling(t *testing.T) {
	t.Parallel()
	body := &boundedBody{
		inner:     io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("x"), 64))),
		remaining: 8,
	}
	read, err := io.ReadAll(body)
	if err == nil {
		t.Fatal("an oversized body was accepted")
	}
	if !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("oversized body error = %v", err)
	}
	if len(read) != 8 {
		t.Fatalf("bounded read returned %d bytes, want the 8 it was allowed", len(read))
	}
}

// The node writes without end on purpose: a finite body fails decoding with or without the bound.
func TestRPCRefusesAnEndlessNodeResponse(t *testing.T) {
	t.Parallel()
	var served atomic.Int64
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"`))
		chunk := bytes.Repeat([]byte("A"), 1<<20)
		for {
			written, err := w.Write(chunk)
			served.Add(int64(written))
			if err != nil || r.Context().Err() != nil {
				return
			}
		}
	}))
	t.Cleanup(node.Close)

	client := NewRPC(node.URL, 0)
	done := make(chan error, 1)
	go func() {
		_, err := client.GetSignaturesForAddressWithOpts(
			context.Background(), solanago.SystemProgramID,
			&solana_rpc.GetSignaturesForAddressOpts{Commitment: solana_rpc.CommitmentFinalized},
		)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("an endless node response was accepted")
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the client was still reading an endless response after 30s "+
			"(%d bytes served); an unbounded body ends when the process runs out of memory",
			served.Load())
	}
}

func TestRPCPacesCallsAndHonoursTheContext(t *testing.T) {
	t.Parallel()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":1}`))
	}))
	t.Cleanup(node.Close)

	const rps, calls = 50.0, 5
	client := NewRPC(node.URL, rps)
	started := time.Now()
	for call := range calls {
		var slot uint64
		if err := client.RPCCallForInto(context.Background(), &slot, "getSlot", nil); err != nil {
			t.Fatalf("call %d: %v", call, err)
		}
	}
	elapsed, floor := time.Since(started), time.Duration(float64(time.Second)*(calls-1)/rps)
	if elapsed < floor {
		t.Fatalf("%d calls at %v/s took %v, want at least the %v of gaps between them",
			calls, rps, elapsed, floor)
	}

	// At 1/s the next call would wait a second; with its context cancelled it must not wait at all.
	slow := NewRPC(node.URL, 1)
	var slot uint64
	if err := slow.RPCCallForInto(context.Background(), &slot, "getSlot", nil); err != nil {
		t.Fatalf("first call at 1/s: %v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	started = time.Now()
	err := slow.RPCCallForInto(cancelled, &slot, "getSlot", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if waited := time.Since(started); waited >= time.Second {
		t.Fatalf("a cancelled call waited %v for its rate-limit turn", waited)
	}
}

func TestAKeyedEndpointNeverAppearsInAnError(t *testing.T) {
	t.Parallel()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("upstream busy"))
	}))
	t.Cleanup(node.Close)
	host := strings.TrimPrefix(node.URL, "http://")

	for name, endpoint := range map[string]string{
		"status error":    node.URL + "/v2/SECRETPATHKEY?api-key=SECRETQUERYKEY",
		"transport error": "http://user:SECRETPASS@127.0.0.1:1/v2/SECRETPATHKEY?api-key=SECRETQUERYKEY",
	} {
		t.Run(name, func(t *testing.T) {
			var slot uint64
			err := NewRPC(endpoint, 0).RPCCallForInto(context.Background(), &slot, "getSlot", nil)
			if err == nil {
				t.Fatal("the call succeeded against a refusing endpoint")
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("the error carries the endpoint's key: %v", err)
			}
			if name == "status error" {
				if !strings.Contains(err.Error(), host) {
					t.Fatalf("the error lost the host an operator needs: %v", err)
				}
				var httpErr *jsonrpc.HTTPError
				if !errors.As(err, &httpErr) || httpErr.Code != http.StatusServiceUnavailable {
					t.Fatalf("the status is no longer reachable through the error: %v", err)
				}
			} else if !errors.Is(err, syscall.ECONNREFUSED) {
				t.Fatalf("the cause is no longer reachable through the error: %v", err)
			}
		})
	}

	t.Run("batch status error", func(t *testing.T) {
		_, err := NewRPC(node.URL+"/v2/SECRETPATHKEY?api-key=SECRETQUERYKEY", 0).RPCCallBatch(
			context.Background(), jsonrpc.RPCRequests{jsonrpc.NewRequest("getSlot")})
		if err == nil {
			t.Fatal("the batch succeeded against a refusing endpoint")
		}
		if strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), host) {
			t.Fatalf("batch error = %v, want the host and never the key", err)
		}
	})
}

func TestANodeRefusalIsOneLineAndTheSameEveryTime(t *testing.T) {
	t.Parallel()

	refusal := func() error {
		return &jsonrpc.RPCError{Code: -32015, Message: "Transaction version (1) is not supported"}
	}

	first := redact(refusal()).Error()
	second := redact(refusal()).Error()

	if strings.Contains(first, "\n") {
		t.Fatalf("a node refusal is still multi-line:\n%s", first)
	}
	if first != second {
		t.Fatalf("one failure produced two different strings:\n%s\n%s", first, second)
	}
	if strings.Contains(first, "0x") {
		t.Fatalf("the error carries a pointer address: %s", first)
	}
	if !strings.Contains(first, "-32015") ||
		!strings.Contains(first, "Transaction version (1) is not supported") {
		t.Fatalf("the code or the message was lost: %s", first)
	}

	wrapped := fmt.Errorf("read Solana slot 499865286: %w", redact(refusal()))
	if strings.Contains(wrapped.Error(), "\n") {
		t.Fatalf("the wrapped form is still multi-line:\n%s", wrapped.Error())
	}
	if !strings.Contains(wrapped.Error(), "read Solana slot 499865286") {
		t.Fatalf("the caller's own context was lost: %s", wrapped.Error())
	}

	var rpcErr *jsonrpc.RPCError
	if !errors.As(wrapped, &rpcErr) || rpcErr.Code != -32015 {
		t.Fatalf("the refusal is no longer classifiable: %v", wrapped)
	}
}

func TestANodeRefusalKeepsItsDataWhenTheNodeSentAny(t *testing.T) {
	t.Parallel()
	err := redact(&jsonrpc.RPCError{
		Code:    -32015,
		Message: "Transaction version (1) is not supported",
		Data:    map[string]any{"maxSupportedTransactionVersion": 1},
	})
	if !strings.Contains(err.Error(), "maxSupportedTransactionVersion") {
		t.Fatalf("the node's data was dropped: %s", err.Error())
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("data brought the newlines back:\n%s", err.Error())
	}
}

// Cut before any pattern runs over it: 16 MiB took them seconds. The dump stays a dump, since only patterns that read it
// to its end can fold it. A refusal with a failed transaction's longest logs is folded and kept whole.
func TestANodesMegabytesOfErrorAreCutBeforeTheyAreRead(t *testing.T) {
	t.Parallel()
	text := redact(&jsonrpc.RPCError{Code: -32000, Message: strings.Repeat("ї", 1<<20)}).Error()
	if len(text) > maxErrorBytes+64 || !strings.Contains(text, "Code: (int) -32000") || !utf8.ValidString(text) {
		t.Errorf("a 2 MiB refusal reads as %d bytes, %.200s; want the start of its dump", len(text), text)
	}

	var logs []string
	for range 100 {
		logs = append(logs, "Program log: "+strings.Repeat("l", 87))
	}
	text = redact(&jsonrpc.RPCError{Code: -32002, Message: "Transaction simulation failed",
		Data: map[string]any{"logs": logs, "err": "BlockhashNotFound"}}).Error()
	if strings.Contains(text, "truncated") || strings.Contains(text, "\n") || !strings.HasPrefix(text, "rpc error -32002") {
		t.Errorf("a failed transaction with 10,000 bytes of logs reads as %d bytes: %.300s", len(text), text)
	}
}

func TestTwoRefusalsJoinedInOneMessageAreBothCompacted(t *testing.T) {
	t.Parallel()
	joined := errors.Join(
		fmt.Errorf("read Solana slot 499865286: %w",
			&jsonrpc.RPCError{Code: 429, Message: "Too many requests for a specific RPC call"}),
		fmt.Errorf("confirm whether Solana slot 499865286 was skipped: %w",
			&jsonrpc.RPCError{Code: 429, Message: "Connection rate limits exceeded"}),
	)

	got := redact(joined).Error()

	if strings.Contains(got, "jsonrpc.RPCError") || strings.Contains(got, "0x") {
		t.Fatalf("a dump survived the join:\n%s", got)
	}
	for _, want := range []string{
		"read Solana slot 499865286",
		"Too many requests for a specific RPC call",
		"confirm whether Solana slot 499865286 was skipped",
		"Connection rate limits exceeded",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("lost %q from the joined report:\n%s", want, got)
		}
	}
	// errors.Join's own separator is the one newline to keep.
	if strings.Count(got, "\n") != 1 {
		t.Fatalf("want exactly the join's own separator, got %d newlines:\n%s",
			strings.Count(got, "\n"), got)
	}
}

func TestATransientRefusalIsAbsorbedRatherThanEndingTheDrain(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		// Providers send a 429 with a JSON body or an empty one; both must be absorbed.
		"json body":  `{"jsonrpc":"2.0","id":1,"error":{"code":429,"message":"Too many requests"}}`,
		"empty body": "",
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(body))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":499999999}`))
			}))
			t.Cleanup(node.Close)

			var slot uint64
			err := NewRPC(node.URL, 0).RPCCallForInto(context.Background(), &slot, "getSlot", nil)
			if err != nil {
				t.Fatalf("a single 429 was not absorbed: %v", err)
			}
			if slot != 499999999 {
				t.Fatalf("slot = %d, want the answer from the retry", slot)
			}
			if got := calls.Load(); got != 2 {
				t.Fatalf("made %d calls, want exactly 2 (the refusal and one retry)", got)
			}
		})
	}
}

func TestANodeThatKeepsRefusingStillFails(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(node.Close)

	var slot uint64
	err := NewRPC(node.URL, 0).RPCCallForInto(context.Background(), &slot, "getSlot", nil)
	if err == nil {
		t.Fatal("a node refusing every attempt reported success")
	}
	if got := calls.Load(); got > 4 {
		t.Fatalf("made %d attempts; the retry is meant to be bounded", got)
	}
	if !strings.Contains(err.Error(), "429") {
		t.Fatalf("the refusal lost its status: %v", err)
	}
}

func TestAnAlreadyCancelledCallReturnsAtOnce(t *testing.T) {
	t.Parallel()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(node.Close)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var slot uint64
	err := NewRPC(node.URL, 0).RPCCallForInto(ctx, &slot, "getSlot", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the caller's own context error", err)
	}
}

// Unlike the test above, the context ends inside the backoff, so a plain sleep is caught: here the backoff is an hour.
// Not parallel: it lengthens the package's backoff, and parallel tests resume only after the serial ones finish.
func TestTheContextEndingDuringTheBackoffEndsTheRetry(t *testing.T) {
	saved := refusalBackoff
	refusalBackoff = [refusalRetries]time.Duration{time.Hour, time.Hour}
	t.Cleanup(func() { refusalBackoff = saved })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var calls atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		// Once the answer has reached the client, so the cancel lands inside the pause.
		time.AfterFunc(50*time.Millisecond, cancel)
	}))
	t.Cleanup(node.Close)

	start := time.Now()
	var slot uint64
	err := NewRPC(node.URL, 0).RPCCallForInto(ctx, &slot, "getSlot", nil)
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the caller's own context error", err)
	}
	if elapsed > time.Minute {
		t.Fatalf("took %v: the backoff slept instead of watching the context", elapsed)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("made %d attempts; the cancel should have stopped it after the first", got)
	}
}

// A finalized getBlock answer of about 40 MiB: transactions each carrying the 10 KB of logs Agave keeps.
func largeBlockNode(t *testing.T, transactions int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var served atomic.Int64
	logLine := strings.Repeat("L", 10_000)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		asked, _ := io.ReadAll(request.Body)
		// A batch is answered as one: an array of answers.
		batch := bytes.HasPrefix(bytes.TrimSpace(asked), []byte("["))
		var body bytes.Buffer
		if batch {
			body.WriteByte('[')
		}
		body.WriteString(`{"jsonrpc":"2.0","id":1,"result":{"blockhash":"9zt5Vw2rQ3PQ7DoTJFxMv4wcDdvfxpWt3Z9dyBnZ3XPd",` +
			`"previousBlockhash":"3sPCM8mM9xz1hXo1MHwHaRi9mrgD3Yr5LmHrpFwEDKfw","parentSlot":99,` +
			`"blockHeight":90,"blockTime":1700000000,"transactions":[`)
		for index := range transactions {
			if index > 0 {
				body.WriteByte(',')
			}
			fmt.Fprintf(&body, `{"transaction":["AQ==","base64"],"meta":{"err":null,"fee":5000,`+
				`"preBalances":[10,0],"postBalances":[5,5],"logMessages":[%q]}}`, logLine)
		}
		body.WriteString(`]}}`)
		if batch {
			body.WriteByte(']')
		}
		served.Store(int64(body.Len()))
		_, _ = w.Write(body.Bytes())
	}))
	t.Cleanup(node.Close)
	return node, &served
}

// The decoder reports a refused body as malformed JSON; the call names the ceiling instead.
func TestAnAnswerPastTheCeilingIsNamedAsSuch(t *testing.T) {
	t.Parallel()
	node, served := largeBlockNode(t, 128)
	_, err := newRPC(node.URL, 0, 1<<20).GetBlockWithOpts(context.Background(), 100, &solana_rpc.GetBlockOpts{
		Commitment: solana_rpc.CommitmentFinalized, TransactionDetails: solana_rpc.TransactionDetailsFull,
	})
	if served.Load() <= 1<<20 {
		t.Fatalf("premise: the block answer is %d bytes, not above the 1 MiB ceiling", served.Load())
	}
	if !errors.Is(err, ErrResponseTooLarge) || !strings.Contains(err.Error(), "getBlock answered with more than 1 MiB") {
		t.Fatalf("an answer past the ceiling = %v, want ErrResponseTooLarge naming the call and the ceiling", err)
	}
}

// The batch and callback paths keep the same record: their decoders, like solana-go's, lose a refusal's cause.
func TestABatchOrCallbackAnswerPastTheCeilingIsNamedAsSuch(t *testing.T) {
	t.Parallel()
	node, served := largeBlockNode(t, 128)
	client := newRPC(node.URL, 0, 1<<20)
	_, batchErr := client.RPCCallBatch(context.Background(), jsonrpc.RPCRequests{jsonrpc.NewRequest("getBlock", 100)})
	callbackErr := client.RPCCallWithCallback(context.Background(), "getBlock", []any{100},
		func(_ *http.Request, response *http.Response) error {
			if _, err := io.ReadAll(response.Body); err != nil {
				return errors.New("could not decode body to rpc response")
			}
			return nil
		})
	if served.Load() <= 1<<20 {
		t.Fatalf("premise: the block answer is %d bytes, not above the 1 MiB ceiling", served.Load())
	}
	for name, err := range map[string]error{"batch": batchErr, "callback": callbackErr} {
		if !errors.Is(err, ErrResponseTooLarge) || !strings.Contains(err.Error(), "answered with more than 1 MiB") {
			t.Errorf("%s: an answer past the ceiling = %v, want ErrResponseTooLarge naming the ceiling", name, err)
		}
	}
}

func TestABlockLargerThanThirtyTwoMiBIsRead(t *testing.T) {
	t.Parallel()
	const transactions = 4096
	node, served := largeBlockNode(t, transactions)
	block, err := NewRPC(node.URL, 0).GetBlockWithOpts(context.Background(), 100, &solana_rpc.GetBlockOpts{
		Commitment: solana_rpc.CommitmentFinalized, TransactionDetails: solana_rpc.TransactionDetailsFull,
	})
	if served.Load() <= 32<<20 {
		t.Fatalf("premise: the block answer is %d bytes, not above 32 MiB", served.Load())
	}
	if err != nil {
		t.Fatalf("a %d-byte block answer was refused: %v", served.Load(), err)
	}
	if len(block.Transactions) != transactions || block.ParentSlot != 99 {
		t.Fatalf("read %d transactions with parent slot %d, want %d and 99",
			len(block.Transactions), block.ParentSlot, transactions)
	}
}

// A streamed read bounds each element itself, so no ceiling applies to its whole answer; any other keeps it.
func TestAStreamedAnswerIsNotHeldToTheCeiling(t *testing.T) {
	t.Parallel()
	node, served := largeBlockNode(t, 128)
	read := func(ctx context.Context) (int64, error) {
		var length int64
		err := newRPC(node.URL, 0, 1<<20).RPCCallWithCallback(ctx, "getBlock", []any{100},
			func(_ *http.Request, response *http.Response) error {
				var err error
				length, err = io.Copy(io.Discard, response.Body)
				return err
			})
		return length, err
	}
	if length, err := read(Streamed(context.Background())); err != nil || length != served.Load() || length <= 1<<20 {
		t.Fatalf("a streamed %d-byte answer read %d bytes: %v", served.Load(), length, err)
	}
	if _, err := read(context.Background()); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("the same answer unstreamed = %v, want the ceiling", err)
	}
}

// A callback that answers a 429 before reading anything is retried, as every other call is.
func TestACallbackRefusedWithA429IsRetried(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":7}`))
	}))
	t.Cleanup(node.Close)
	var body string
	err := NewRPC(node.URL, 0).RPCCallWithCallback(context.Background(), "getBlock", []any{100},
		func(_ *http.Request, response *http.Response) error {
			if response.StatusCode == http.StatusTooManyRequests {
				return jsonrpc.NewHTTPError(response.StatusCode, errors.New("refused"))
			}
			read, err := io.ReadAll(response.Body)
			body = string(read)
			return err
		})
	if err != nil || calls.Load() != 2 || !strings.Contains(body, `"result":7`) {
		t.Fatalf("a 429 then an answer = %q after %d calls, %v; want one retry", body, calls.Load(), err)
	}
}
