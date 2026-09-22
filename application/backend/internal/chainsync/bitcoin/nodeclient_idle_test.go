package bitcoin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// Core's -rpcservertimeout default; Core closes idle keep-alive connections after it.
const bitcoinCoreServerTimeout = 30 * time.Second

func TestThePooledConnectionIsDroppedBeforeTheNodeDropsIt(t *testing.T) {
	client, err := NewNodeClient(NodeConfig{Endpoint: "http://node.invalid:38332"})
	if err != nil {
		t.Fatalf("build the node client: %v", err)
	}
	transport, ok := client.http.Transport.(*http.Transport)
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
