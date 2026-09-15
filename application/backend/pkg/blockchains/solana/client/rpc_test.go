package client

import (
	"bytes"
	"context"
	"errors"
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
