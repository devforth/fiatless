package bitcoin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// nodeResult is a getblock verbosity-3 fragment written the way Core writes it:
// keys in protocol order (NOT alphabetical) and BTC as a JSON decimal.
//
// Both properties are load-bearing for the test below. Any client that decodes
// into a map and re-marshals reorders the keys, and any client that decodes the
// value into a float64 has already lost satoshis.
const nodeResult = `{"tx":[{"txid":"ab","vout":[{"value":0.00012345,"n":0}]}],"height":800000}`

func newTestNode(t *testing.T, handler http.HandlerFunc) *NodeClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewNodeClient(NodeConfig{
		Endpoint: server.URL, Username: "rpcuser", Password: "rpcpassword",
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// TestNodeClientHandsBackTheNodesBytesUnread is the whole reason this adapter
// exists instead of pkg/blockchains/bitcoin/client. The result must reach the
// Source byte-for-byte so the decimal→satoshi conversion in satoshisOf is the
// only parse that ever runs on a monetary field.
func TestNodeClientHandsBackTheNodesBytesUnread(t *testing.T) {
	var seenMethod, seenParams, seenAuth string
	client := newTestNode(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Error(err)
		}
		seenMethod, seenParams = request.Method, string(request.Params)
		user, password, _ := r.BasicAuth()
		seenAuth = user + ":" + password
		fmt.Fprintf(w, `{"result":%s,"error":null,"id":1}`, nodeResult)
	})

	raw, err := client.Block(context.Background(), "abc", 3)
	if err != nil {
		t.Fatalf("read block: %v", err)
	}
	if string(raw) != nodeResult {
		t.Fatalf("result was rewritten on the way through:\n got %s\nwant %s", raw, nodeResult)
	}
	if seenMethod != "getblock" || seenParams != `["abc",3]` {
		t.Fatalf("node was asked %s%s", seenMethod, seenParams)
	}
	if seenAuth != "rpcuser:rpcpassword" {
		t.Fatalf("basic auth = %q", seenAuth)
	}
}

// TestNodeClientAbortsWithItsCaller proves the caller's context reaches the
// socket. The old client built its own context.Background(), so a cancelled
// scan left the node call running past the scanner's lease — and a lease that
// expires while its work continues is how two replicas commit one block.
func TestNodeClientAbortsWithItsCaller(t *testing.T) {
	// The handler reports which branch it took, so this test also proves the
	// cancellation reached the node rather than merely abandoning the response.
	aborted := make(chan bool, 1)
	client := newTestNode(t, func(w http.ResponseWriter, r *http.Request) {
		// net/http only starts watching the connection for a client disconnect
		// once the request body has been drained, so this read is what makes the
		// handler's context observable at all.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
			aborted <- true
		case <-time.After(2 * time.Second):
			aborted <- false
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := client.BlockCount(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("call returned after %s, so it did not abort with its caller", elapsed)
	}
	if !<-aborted {
		t.Fatal("the node never saw the cancellation, so the in-flight call outlived the scan")
	}
}

// TestNodeClientReportsNodeErrorsBehindAn500 pins the ordering that makes an
// operator's life bearable: Core answers a well-formed JSON-RPC error with HTTP
// 500, so a client that checks the status first replaces every actionable
// message with "500 Internal Server Error".
func TestNodeClientReportsNodeErrorsBehindAn500(t *testing.T) {
	client := newTestNode(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w,
			`{"result":null,"error":{"code":-8,"message":"Block height out of range"},"id":1}`)
	})

	_, err := client.BlockHash(context.Background(), 9_000_000)
	if err == nil {
		t.Fatal("client accepted an error response")
	}
	if !strings.Contains(err.Error(), "Block height out of range") ||
		!strings.Contains(err.Error(), "-8") {
		t.Fatalf("error = %v, want the node's own code and message", err)
	}
}

type fakeChainInfo struct {
	info ChainInfo
	err  error
}

func (f fakeChainInfo) ChainInfo(context.Context) (ChainInfo, error) { return f.info, f.err }

// TestPreflightPrevoutsRefusesNodesThatCannotServeThem covers the startup half
// of ErrPrevoutUnavailable. Core omits prevout silently rather than failing, so
// a node caught here is a node that would otherwise have dropped every debit and
// overstated every fee without a single error.
func TestPreflightPrevoutsRefusesNodesThatCannotServeThem(t *testing.T) {
	for _, test := range []struct {
		name     string
		info     ChainInfo
		from     uint64
		refused  bool
		mentions string
	}{
		{
			name: "pre-25.0 has no verbosity 3 prevouts",
			info: ChainInfo{Version: 240001}, from: 800_000,
			refused: true, mentions: "240001",
		},
		{
			name: "pruned above the resume position",
			info: ChainInfo{Version: 250100, Pruned: true, PruneHeight: 800_001},
			from: 800_000, refused: true, mentions: "pruned to block 800001",
		},
		{
			name: "pruned below the resume position still has the undo data",
			info: ChainInfo{Version: 250100, Pruned: true, PruneHeight: 799_000},
			from: 800_000,
		},
		{
			name: "modern unpruned node",
			info: ChainInfo{Version: 280000}, from: 800_000,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := PreflightPrevouts(
				context.Background(), fakeChainInfo{info: test.info}, test.from)
			if !test.refused {
				if err != nil {
					t.Fatalf("usable node was refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrPrevoutUnavailable) {
				t.Fatalf("error = %v, want ErrPrevoutUnavailable", err)
			}
			if !strings.Contains(err.Error(), test.mentions) {
				t.Fatalf("error = %v, want it to mention %q", err, test.mentions)
			}
		})
	}
}
