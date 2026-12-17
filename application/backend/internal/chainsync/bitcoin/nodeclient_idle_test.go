package bitcoin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// Core's -rpcservertimeout default; Core closes idle keep-alive connections after it.
const bitcoinCoreServerTimeout = 30 * time.Second

func TestThePooledConnectionIsDroppedBeforeTheNodeDropsIt(t *testing.T) {
	client, err := NewNodeClient(NodeConfig{Endpoint: "http://node.invalid:38332"})
	if err != nil {
		t.Fatalf("build the node client: %v", err)
	}
	stall, _ := client.http.Transport.(httpclient.StallTransport)
	transport, ok := stall.Base.(*http.Transport)
	if !ok {
		t.Fatalf("the node client left Transport as %T, so it pools on "+
			"http.DefaultTransport's 90-second idle timeout", client.http.Transport)
	}
	if transport.IdleConnTimeout <= 0 {
		t.Fatal("the node client pools idle connections without a timeout")
	}
	if transport.IdleConnTimeout >= bitcoinCoreServerTimeout {
		t.Fatalf("idle connections are held for %s, and Bitcoin Core closes them "+
			"after %s: the pool will hand out a connection the node is closing",
			transport.IdleConnTimeout, bitcoinCoreServerTimeout)
	}
}

// A protocol-maximum block answers in some 1 GB, past a fixed deadline on a slow link though the scanner's lease
// allows it: a call is stopped only when nothing arrives for the timeout.
func TestABlockStillArrivingRunsPastTheTimeoutAndAStalledOneStops(t *testing.T) {
	const idle = 200 * time.Millisecond
	serve := func(gap time.Duration) string {
		node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"result":`)
			for range 10 {
				_, _ = fmt.Fprint(w, " ")
				w.(http.Flusher).Flush()
				select {
				case <-time.After(gap):
				case <-r.Context().Done():
					return
				}
			}
			_, _ = fmt.Fprint(w, `322278,"error":null,"id":1}`)
		}))
		t.Cleanup(node.Close)
		return node.URL
	}
	count := func(url string) (uint64, error) {
		client, err := NewNodeClient(NodeConfig{Endpoint: url, Timeout: idle})
		if err != nil {
			t.Fatal(err)
		}
		return client.BlockCount(context.Background())
	}

	if height, err := count(serve(idle / 4)); err != nil || height != 322278 {
		t.Fatalf("an answer arriving for longer than the timeout, never that long apart = %d, %v", height, err)
	}
	if _, err := count(serve(time.Hour)); !errors.Is(err, httpclient.ErrStalled) {
		t.Fatalf("an answer that stopped arriving = %v, want it stopped by name", err)
	}
}

// Non-vacuity: a transport refusing every connection would pass the test above.
func TestTheNodeClientStillTalksToANode(t *testing.T) {
	var calls atomic.Int64
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var request struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		if request.Method != "getblockcount" {
			t.Errorf("unexpected method %q", request.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"result":322278,"error":null,"id":1}`)
	}))
	t.Cleanup(node.Close)

	client, err := NewNodeClient(NodeConfig{Endpoint: node.URL})
	if err != nil {
		t.Fatalf("build the node client: %v", err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		height, err := client.BlockCount(context.Background())
		if err != nil {
			t.Fatalf("call %d: %v", attempt, err)
		}
		if height != 322278 {
			t.Fatalf("call %d returned height %d", attempt, height)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("the node saw %d calls, want 2", calls.Load())
	}
}
