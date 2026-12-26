package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

func streamingNode(t *testing.T, answer func(w io.Writer, method string)) *EthereumClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		if request.Method == "forbidden" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		answer(w, request.Method)
	}))
	t.Cleanup(server.Close)
	client, err := NewRestrictedEthereumClient(server.URL, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

// The result is handed over as it arrives; a JSON-RPC error and an HTTP status keep the shapes callers classify a
// method by, as go-ethereum's CallContext returns them.
func TestAStreamedCallReadsItsResultAndKeepsTheErrorShapes(t *testing.T) {
	client := streamingNode(t, func(w io.Writer, method string) {
		switch method {
		case "missing":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"the method missing does not exist"}}`)
		case "empty":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1}`)
		case "null-before":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":null,"result":[1,2,3]}`)
		case "null-after":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":[1,2,3],"error":null}`)
		default:
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":[1,2,3]}`)
		}
	})
	// A proxy that serializes a response struct sends "error":null, before or after the result: no error.
	for _, method := range []string{"debug_traceBlockByNumber", "null-before", "null-after"} {
		var sum int
		err := client.StreamCall(context.Background(), method, []any{"0x1"},
			func(stream *httpclient.JSONStream) error {
				return stream.Array(func() error {
					var value int
					err := stream.Decode(&value)
					sum += value
					return err
				})
			})
		if err != nil || sum != 6 {
			t.Fatalf("%s: read %d, %v; want the result's elements", method, sum, err)
		}
	}

	skip := func(stream *httpclient.JSONStream) error { return stream.Skip() }
	var rpcErr gethrpc.Error
	if err := client.StreamCall(context.Background(), "missing", nil, skip); !errors.As(err, &rpcErr) ||
		rpcErr.ErrorCode() != -32601 || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("a JSON-RPC error = %v, want it as an rpc.Error with its code", err)
	}
	var status interface{ HTTPStatusCode() int }
	if err := client.StreamCall(context.Background(), "forbidden", nil, skip); !errors.As(err, &status) ||
		status.HTTPStatusCode() != http.StatusForbidden {
		t.Fatalf("an HTTP 403 = %v, want its status", err)
	}
	if err := client.StreamCall(context.Background(), "empty", nil, skip); err == nil {
		t.Fatal("an answer with neither result nor error was read as one")
	}
}

// Erigon to v3.3.0 streams a failed call as a null result with the error after it: the error is the answer, whatever the
// reader makes of null. A null alone is the reader's to judge.
func TestAnErrorAfterANullResultIsTheCallsError(t *testing.T) {
	client := streamingNode(t, func(w io.Writer, method string) {
		answer := `{"jsonrpc":"2.0","id":1,"result":null`
		if method == "fails" {
			answer += `,"error":{"code":-32000,"message":"execution timeout"}`
		}
		_, _ = io.WriteString(w, answer+`}`)
	})
	refused := errors.New("want an object")
	for name, read := range map[string]func(*httpclient.JSONStream) error{
		"a reader that takes null as none": func(stream *httpclient.JSONStream) error { return stream.Skip() },
		"a reader that refuses null": func(stream *httpclient.JSONStream) error {
			if _, err := stream.Token(); err != nil {
				return err
			}
			return refused
		},
	} {
		var failure gethrpc.Error
		if err := client.StreamCall(context.Background(), "fails", nil, read); !errors.As(err, &failure) ||
			failure.ErrorCode() != -32000 || failure.Error() != "execution timeout" {
			t.Errorf("%s: %v, want the node's error", name, err)
		}
		if err := client.StreamCall(context.Background(), "answers null", nil, read); (err != nil) !=
			(name == "a reader that refuses null") || err != nil && !errors.Is(err, refused) {
			t.Errorf("%s: null alone reads as %v", name, err)
		}
	}
}

// A result past any ceiling, one value at a time: the heap holds a value, not the answer.
func TestAStreamedResultOfAnySizeIsHeldAValueAtATime(t *testing.T) {
	value := strings.Repeat("ab", 4<<20)
	const values = 48
	client := streamingNode(t, func(w io.Writer, _ string) {
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":[`)
		for index := range values {
			if index > 0 {
				_, _ = io.WriteString(w, ",")
			}
			_, _ = fmt.Fprintf(w, `{"input":"0x%s"}`, value)
		}
		_, _ = io.WriteString(w, `]}`)
	})
	live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	runtime.GC()
	metrics.Read(live)
	base := live[0].Value.Uint64()
	var peak atomic.Uint64
	stop, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				metrics.Read(live)
				peak.Store(max(peak.Load(), live[0].Value.Uint64()))
			}
		}
	}()
	read := 0
	err := client.StreamCall(context.Background(), "debug_traceBlockByNumber", nil,
		func(stream *httpclient.JSONStream) error {
			return stream.Array(func() error { read++; return stream.Skip() })
		})
	close(stop)
	<-sampled
	grew := max(peak.Load(), base) - base
	if err != nil || read != values {
		t.Fatalf("read %d of %d values: %v", read, values, err)
	}
	// One 8 MiB value, as decoded and in the decoder's buffer; the answer is 384 MiB.
	if grew > 96<<20 {
		t.Fatalf("the live heap grew %d MiB reading a 384 MiB answer: more than a value was held", grew>>20)
	}
	t.Logf("384 MiB answer read a value at a time, live heap +%d MiB", grew>>20)
}
