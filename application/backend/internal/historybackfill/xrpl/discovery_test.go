package xrpl

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

type captureNode struct {
	params   map[string]any
	response string
	status   int
}

func (c *captureNode) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		var request struct {
			Params []map[string]any `json:"params"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		if len(request.Params) == 1 {
			c.params = request.Params[0]
		}
		if c.status != 0 {
			w.WriteHeader(c.status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, c.response)
	}))
	t.Cleanup(server.Close)
	return server
}

// Also reads ledger_index from both api_version layouts.
func TestDiscoveryWalksForwardInsideTheGivenRange(t *testing.T) {
	node := &captureNode{response: `{"result":{"transactions":[
		{"ledger_index":901},
		{"tx":{"ledger_index":902}}
	],"marker":{"ledger":902,"seq":3}}}`}
	server := node.serve(t)
	discovery, err := NewNodeDiscovery(server.URL, server.Client())
	if err != nil {
		t.Fatalf("compose discovery: %v", err)
	}

	page, err := discovery.LedgersForAccount(
		context.Background(), walletAddress, testFloorLedger, 1000, nil, 50)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(page.Ledgers) != 2 || page.Ledgers[0] != 901 || page.Ledgers[1] != 902 {
		t.Fatalf("ledgers = %v, want both api layouts read", page.Ledgers)
	}
	if len(page.Marker) == 0 {
		t.Fatal("the node's marker was dropped; the walk would restart every delivery")
	}
	if node.params["forward"] != true {
		t.Fatalf("forward = %v, want true; a backward walk's progress is a suffix "+
			"and a lost marker skips the unread OLD end permanently", node.params["forward"])
	}
	if node.params["ledger_index_max"] != float64(1000) {
		t.Fatalf("ledger_index_max = %v, want the caller's frozen boundary 1000",
			node.params["ledger_index_max"])
	}
	if node.params["ledger_index_min"] != float64(testFloorLedger) {
		t.Fatalf("ledger_index_min = %v, want the configured floor (%d)",
			node.params["ledger_index_min"], testFloorLedger)
	}
	if _, sent := node.params["marker"]; sent {
		t.Fatal("a first page sent a marker")
	}
}

func TestDiscoveryRefusesAnEntryWithNoLedgerIndex(t *testing.T) {
	node := &captureNode{response: `{"result":{"transactions":[{"tx":{}}]}}`}
	server := node.serve(t)
	discovery, err := NewNodeDiscovery(server.URL, server.Client())
	if err != nil {
		t.Fatalf("compose discovery: %v", err)
	}
	if _, err := discovery.LedgersForAccount(
		context.Background(), walletAddress, testFloorLedger, 1000, nil, 50); err == nil {
		t.Fatal("an entry with no ledger index was accepted")
	}
}

// XRPL ledger indexes are 32-bit; a larger one would wrap where the walk keeps ledgers.
func TestDiscoveryRefusesALedgerIndexPast32Bits(t *testing.T) {
	for index, want := range map[string]error{
		"4294967295": nil, "4294967296": ErrLedgerIndexInvalid,
		"9223372036854775808": ErrLedgerIndexInvalid, "18446744073709551615": ErrLedgerIndexInvalid,
	} {
		node := &captureNode{response: `{"result":{"transactions":[{"ledger_index":` + index + `}]}}`}
		server := node.serve(t)
		discovery, err := NewNodeDiscovery(server.URL, server.Client())
		if err != nil {
			t.Fatalf("compose discovery: %v", err)
		}
		page, err := discovery.LedgersForAccount(context.Background(), walletAddress, testFloorLedger, 1000, nil, 50)
		if !errors.Is(err, want) || want == nil && (len(page.Ledgers) != 1 || page.Ledgers[0] != 4294967295) {
			t.Errorf("ledger index %s: ledgers %v, err %v; want %v", index, page.Ledgers, err, want)
		}
	}
}

func TestDiscoverySurfacesACommandFailure(t *testing.T) {
	node := &captureNode{response: `{"result":{"status":"error","error":"actMalformed"}}`}
	server := node.serve(t)
	discovery, err := NewNodeDiscovery(server.URL, server.Client())
	if err != nil {
		t.Fatalf("compose discovery: %v", err)
	}
	if _, err := discovery.LedgersForAccount(
		context.Background(), walletAddress, testFloorLedger, 1000, nil, 50); !errors.Is(err, ErrAccountRejected) {
		t.Fatalf("actMalformed surfaced as %v, want ErrAccountRejected: an empty page would end the walk and a bare error would be retried", err)
	}
}

func TestDiscoveryRefusesAnUnboundedCeiling(t *testing.T) {
	node := &captureNode{response: `{"result":{"transactions":[]}}`}
	server := node.serve(t)
	discovery, err := NewNodeDiscovery(server.URL, server.Client())
	if err != nil {
		t.Fatalf("compose discovery: %v", err)
	}
	if _, err := discovery.LedgersForAccount(
		context.Background(), walletAddress, testFloorLedger, 0, nil, 50); err == nil {
		t.Fatal("an unbounded ceiling was accepted")
	}
	if _, err := NewNodeDiscovery(server.URL, nil); err == nil {
		t.Fatal("discovery composed without a rate-limited client")
	}
}

// A value larger than any valid answer holds is refused by name, never cut into malformed JSON.
func TestDiscoveryBoundsTheResponseBody(t *testing.T) {
	padding := strings.Repeat("a", 1<<20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{
			"transactions": []any{}, "ledger_index_min": 1, "ledger_index_max": 1000,
			"padding": padding,
		}})
	}))
	defer server.Close()

	discovery, err := NewNodeDiscovery(server.URL, server.Client())
	if err != nil {
		t.Fatalf("compose discovery: %v", err)
	}
	discovery.valueBytes = 256 << 10
	if _, err := discovery.LedgersForAccount(
		context.Background(), walletAddress, testFloorLedger, 1000, nil, 50); !errors.Is(err, httpclient.ErrResponseTooLarge) {
		t.Fatalf("a body past every bound gave %v, want the named refusal; the read is unbounded or cut", err)
	}
}

// The ledger reader's sibling: a few gzip bytes inflated inside the transport, past what the value ceiling
// counts. The node is asked for none, and a compressed answer anyway is refused uninflated.
func TestDiscoveryAsksTheNodeForNoCompression(t *testing.T) {
	var compressed bytes.Buffer
	zipper := gzip.NewWriter(&compressed)
	_ = json.NewEncoder(zipper).Encode(map[string]any{"result": map[string]any{
		"transactions": []any{}, "ledger_index_min": 1, "ledger_index_max": 1000,
	}})
	_ = zipper.Close()
	var asked atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.Header.Get("Accept-Encoding"))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	}))
	defer server.Close()
	discovery, err := NewNodeDiscovery(server.URL, server.Client())
	if err != nil {
		t.Fatalf("compose discovery: %v", err)
	}
	_, err = discovery.LedgersForAccount(context.Background(), walletAddress, testFloorLedger, 1000, nil, 50)
	if asked.Load() != "identity" || err == nil {
		t.Fatalf("asked for %q; a gzip answer anyway = %v, want refused uninflated", asked.Load(), err)
	}
}
