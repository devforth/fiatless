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

	solanago "github.com/gagliardetto/solana-go"
	solana_rpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

// TestBoundedBodyRefusesPastTheCeiling is the unit half: the reader hands back
// everything up to the limit and then refuses, rather than truncating into what
// looks like a malformed node.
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

// TestRPCRefusesAnEndlessNodeResponse is the composed half, through the client
// every Solana lane actually uses.
//
// solana-go's own constructors read a response body with no ceiling, so a node
// answering with an endless stream is buffered until the process dies — and
// this is the one client the scanner, the history lane, the withdrawal lane and
// the consolidation lane all speak through, so that single node takes the whole
// deployment down rather than one lane.
//
// The node here writes WITHOUT END, deliberately. A fixture that stops after
// some multiple of the limit passes whether or not the bound exists, because
// the decoder then fails on the truncated JSON either way — the only thing that
// distinguishes a bounded client from an unbounded one is that the bounded one
// comes back at all.
func TestRPCRefusesAnEndlessNodeResponse(t *testing.T) {
	t.Parallel()
	var served atomic.Int64
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// A well-formed prefix and then a string that never closes: the shape a
		// compromised endpoint or a misrouted log file produces.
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

// TestRPCPacesCallsAndHonoursTheContext holds the limiter to the two things
// the lanes rely on: calls are spaced at the configured rate, and a lane whose
// context is already gone leaves the queue at once rather than waiting its
// turn — the reason the limiter waits under the request context instead of
// blocking unconditionally.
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
	for call := 0; call < calls; call++ {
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

	// At 1/s the first call spends the burst and the next would wait a whole
	// second; with its context already cancelled it must not wait at all.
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

// TestAKeyedEndpointNeverAppearsInAnError.
//
// Every keyed Solana provider puts the key in the URL: Helius as a query
// parameter, Alchemy and QuickNode in the path. solana-go prints the request
// URL inside every transport and status error ("rpc call getBlock() on
// https://…/v2/<key>: …"), and net/http's url.Error does the same, and those
// errors land in the log and in task_health.last_error. The client keeps the
// scheme and host, which is what an operator needs, and nothing after them.
// The error's type and cause stay reachable, because the source classifies
// refusals by them.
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

	// The batch path renders the URL through its own messages.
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

// TestANodeRefusalIsOneLineAndTheSameEveryTime.
//
// solana-go's jsonrpc.RPCError.Error() is `spew.Sdump(e)` (jsonrpc.go:237): a
// multi-line struct dump that opens with the error's own POINTER ADDRESS. It
// reaches the log and task_health.last_error verbatim, which costs three
// things, in rising order of seriousness:
//
//   - it is six lines of Go syntax where an operator wants a sentence;
//   - the address makes two occurrences of ONE failure different strings, so
//     the column cannot be grouped, counted or compared against the previous
//     cycle — every retry looks like a new and unrelated fault;
//   - the address is a fact about this process's memory, written into a
//     database row that outlives the process.
//
// The code and the message are the whole content. Both stay, and the error's
// type stays reachable, because the source classifies refusals by it: -32015
// (unsupported transaction version) and 429 are handled differently.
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

	// Wrapped, which is how it actually arrives: the scanner adds its own
	// context with %w before anything logs it.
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

// TestANodeRefusalKeepsItsDataWhenTheNodeSentAny.
//
// -32015 carries the block's actual version in Data, which is the number that
// says what maxSupportedTransactionVersion the caller should have declared.
// Dropping it would turn a diagnosis into a symptom.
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

// TestTwoRefusalsJoinedInOneMessageAreBothCompacted.
//
// This is the shape the live lane actually produced on devnet, verbatim from
// the log on 2026-09-17: the scanner reads a head and then asks whether the
// slot was skipped, and when both refuse it reports the pair joined. The
// compaction is done on the TEXT for exactly this reason — errors.As walks a
// chain and would find only the first of two joined errors, leaving the second
// as a six-line dump inside an otherwise clean message.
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
	// errors.Join separates with a newline and that separator is the one
	// newline worth keeping: it is the boundary between two findings, not
	// pretty-printing inside one.
	if strings.Count(got, "\n") != 1 {
		t.Fatalf("want exactly the join's own separator, got %d newlines:\n%s",
			strings.Count(got, "\n"), got)
	}
}

// TestATransientRefusalIsAbsorbedRatherThanEndingTheDrain.
//
// A node's refusal must not cost the whole scan cycle. Today one HTTP 429 in
// Heads() returns an error that scan.RunOnce turns into fail(), and
// scan/drain.go does not absorb it: the remaining budget of the drain is
// forfeited. Measured on devnet 2026-09-17: 782 failures in 1424 runs (55%),
// advancing 1.9 slots per drain against a 250-step budget.
//
// The second cost is worse than the lost throughput. fail() also sets
// scanner_stale, and internal/solanaoutbound/worker.go requires it FALSE — so
// every transient refusal from the node ALSO stops Solana payouts, on a
// treasury that is perfectly solvent.
//
// This is deliberately not a rate-limit tuning knob: the retry is bounded, it
// respects the caller's context, and a node that keeps refusing still fails
// the call. It only removes the case where the node said "slow down" and the
// answer was to throw away 45 seconds of budget.
func TestATransientRefusalIsAbsorbedRatherThanEndingTheDrain(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		// Providers differ in what they put in a 429 body. Alchemy sends JSON;
		// the public node sent an empty body on 2026-09-17. Both are the same
		// instruction to the caller and both must be absorbed, which is the
		// whole point of not keying this on a provider's error shape.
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

// TestANodeThatKeepsRefusingStillFails.
//
// The retry is bounded. A provider that is genuinely over its quota must
// surface as a failure, not as a call that hangs for the whole step budget:
// the lane's own health signal is what tells an operator to raise the limit or
// change the node, and a silently-retrying client would hide it.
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
	// And the refusal still reaches the caller as a 429, so the lane can tell
	// "slow down" from "malformed" and the operator sees which it was.
	if !strings.Contains(err.Error(), "429") {
		t.Fatalf("the refusal lost its status: %v", err)
	}
}

// TestAnAlreadyCancelledCallReturnsAtOnce.
//
// A drain whose deadline already passed must not start work: the alternative
// is a step that reports a node failure after the scanner already lost its
// lease, which internal/chainsync/scan/scanner.go treats as a real fault.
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

// TestADeadlineDuringTheBackoffEndsTheRetry.
//
// The test above passes for the wrong reason and does not replace this one: a
// context cancelled BEFORE the call never reaches the backoff, so it cannot
// tell a ctx-aware sleep from a plain one. Replacing the select with
// time.Sleep left it green, which is what this test exists to catch.
//
// Here the deadline expires DURING the first backoff. The retry must abandon
// at once and hand back the caller's error: the step's budget belongs to the
// scanner, and a client that sleeps through the end of it reports a node
// failure for a lease it no longer holds.
func TestADeadlineDuringTheBackoffEndsTheRetry(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(node.Close)

	// Shorter than refusalBackoff[0] (100ms), so it lands inside the pause.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	t.Cleanup(cancel)

	start := time.Now()
	var slot uint64
	err := NewRPC(node.URL, 0).RPCCallForInto(ctx, &slot, "getSlot", nil)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the caller's deadline", err)
	}
	// THE ONLY ASSERTION THAT DISCRIMINATES, and it has to be the clock.
	//
	// A plain time.Sleep(100ms) in place of the ctx-aware select still returns
	// DeadlineExceeded (the next attempt's HTTP call fails on the dead context)
	// and still leaves calls at 1 (that call never reaches the server), so both
	// of those pass either way. What changes is WHEN: the select abandons at
	// the 30ms deadline, the sleep at 100ms. A 250ms bound let the mutant live.
	if elapsed > 80*time.Millisecond {
		t.Fatalf("took %v, want abandonment at the ~30ms deadline: the backoff "+
			"slept past it instead of watching the context", elapsed)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("made %d attempts; the deadline should have stopped it after the first", got)
	}
}
