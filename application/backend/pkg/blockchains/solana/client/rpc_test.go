package client

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	solana_rpc "github.com/gagliardetto/solana-go/rpc"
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
