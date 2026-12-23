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
	"unicode/utf8"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Keys in Core's order and BTC as a JSON decimal: a map or float64 round trip changes the bytes.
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

func TestNodeClientAbortsWithItsCaller(t *testing.T) {
	aborted := make(chan bool, 1)
	client := newTestNode(t, func(w http.ResponseWriter, r *http.Request) {
		// net/http watches for a client disconnect only after the body is drained.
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

// The scanner, the payouts and the sweeps store and log what a call returns: Core's reasons reach it whole, a proxy's
// page in the error's message or in place of the block is cut short and never quotes the request's keyed path.
func TestANodesErrorTextIsBoundedAndNamesNoPath(t *testing.T) {
	refusal := func(message string) error {
		client := newTestNode(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(w, `{"result":null,"error":{"code":-26,"message":%q},"id":1}`, message)
		})
		_, err := client.Call(context.Background(), "sendrawtransaction", "00")
		return err
	}
	for _, reason := range []string{
		"txn-mempool-conflict", "min relay fee not met, 100 < 141", "Block not available (pruned data)",
		"mempool-script-verify-flag-failed (Witness program hash mismatch), input 0 of " + strings.Repeat("a", 64) +
			" (wtxid " + strings.Repeat("b", 64) + "), spending " + strings.Repeat("c", 64) + ":0",
	} {
		if err := refusal(reason); err == nil || !strings.HasSuffix(err.Error(), "Bitcoin node error -26: "+reason) {
			t.Errorf("Core's %q reads %v, want it whole", reason, err)
		}
	}
	// Payouts read a fee refusal by these words.
	if err := refusal("insufficient fee, rejecting replacement " + strings.Repeat("a", 64) +
		"; new feerate 0.00001000 BTC/kvB <= old feerate 0.00001000 BTC/kvB"); !strings.Contains(err.Error(), "insufficient fee") {
		t.Errorf("a cheap replacement reads %v", err)
	}

	page := "Cannot POST /v1/SECRETKEY at https://node.example/v1/SECRETKEY or node.example/v1/SECRETKEY " +
		strings.Repeat("ї ", 1<<12)
	block := newTestNode(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"result":%q,"error":null,"id":1}`, page)
	})
	_, status := newTestNode(t, testutil.AnswerStatusText(page)).Call(context.Background(), "getblockcount")
	for name, err := range map[string]error{
		"error message": refusal(page),
		"status text":   status,
		"block":         block.StreamBlock(context.Background(), "ab", func(*httpclient.JSONStream) error { return nil }),
	} {
		if err == nil || strings.Contains(err.Error(), "SECRETKEY") || len(err.Error()) > 1024 || !utf8.ValidString(err.Error()) {
			t.Errorf("%s: %.300v, want it short and without the path", name, err)
		}
	}
}

type fakeChainInfo struct {
	info ChainInfo
	err  error
}

func (f fakeChainInfo) ChainInfo(context.Context) (ChainInfo, error) { return f.info, f.err }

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
