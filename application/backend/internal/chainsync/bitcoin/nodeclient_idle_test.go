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

// bitcoinCoreServerTimeout is Bitcoin Core's own `-rpcservertimeout`, which
// defaults to 30 seconds ("Timeout during HTTP requests (default: 30)"). Core
// closes an idle keep-alive connection when it expires. This client must let
// go of a pooled connection BEFORE Core does, or it will eventually write a
// request onto a socket the node is closing.
const bitcoinCoreServerTimeout = 30 * time.Second

// TestThePooledConnectionIsDroppedBeforeTheNodeDropsIt.
//
// The signet acceptance ran overnight with 9 to 24 of these an hour:
//
//	read_heads_failed: read Bitcoin block count: call getblockcount:
//	Post "http://bitcoind:38332": EOF
//
// Three numbers explain it. This client was built as
// `&http.Client{Timeout: timeout}` with no Transport, so it used
// http.DefaultTransport, whose IdleConnTimeout is 90 seconds. Core closes an
// idle connection after 30. The Bitcoin scanner polls every 30 seconds. So the
// poll lands exactly as the node is closing the connection the pool is about to
// reuse, the request is written into a socket nobody is reading, and the read
// fails.
//
// net/http does not rescue this: a POST is replayable only when it carries an
// Idempotency-Key, so a `transportReadFromServerError` on a reused connection
// surfaces to the caller instead of being retried on a fresh one.
//
// It is not cosmetic. Scanner.fail marks the checkpoint scanner_stale, and
// `scanner_stale IS FALSE` is what the spend gate and six sweep queries
// require, so every one of these silently gates the Bitcoin sweep off until the
// next clean cycle.
//
// The fix is to stop holding a connection longer than the server will, which is
// a property of the transport this constructor builds.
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

// TestTheNodeClientStillTalksToANode is the non-vacuity half: a transport that
// refused every connection would pass the test above.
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
