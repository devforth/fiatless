package xrpl

import (
	"context"
	"errors"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// captureNode records the account_tx request rippled would have received and
// answers with a canned result.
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

// TestDiscoveryWalksForwardInsideTheGivenRange pins the three things that decide
// whether an XRPL history walk terminates and whether its progress is
// recoverable.
//
// forward=true makes progress a true prefix of the range, so an interrupted walk
// leaves its unread pages at the NEW end. ledger_index_max is the caller's
// frozen boundary and nothing else — there is no path here that reads the node's
// current validated ledger, which is what stops the walk chasing the head. And
// the ledger index is read from BOTH api layouts, because a missing one would
// drop the transaction from the import while the walk moved past it.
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

// TestDiscoveryRefusesAnEntryWithNoLedgerIndex. Treating a missing index as
// ledger 0 would drop that transaction from the import while the walk moved
// past it — a permanently missing deposit with no error anywhere.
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

// TestDiscoverySurfacesACommandFailure. rippled reports command failures inside
// a 200 response, so a status-code-only check would read a rejected query as an
// empty but successful one — and an empty successful page ends the walk.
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

// TestDiscoveryRefusesAnUnboundedCeiling. maxLedger comes from the frozen
// boundary; a zero or negative one means the boundary was misread, and asking
// rippled for it would either error or walk the whole chain.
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

// TestDiscoveryBoundsTheResponseBody. A node — or anything proxying for one —
// can return a body without end. Decoding it straight into memory turns one bad
// response into an OOM that takes live scanning down with the backfill.
//
// The body here is WELL FORMED and merely enormous, which is the only version of
// this test that proves anything: a truncated body fails to decode whether or
// not the read is capped, so a malformed fixture would pass against no limit at
// all.
func TestDiscoveryBoundsTheResponseBody(t *testing.T) {
	padding := strings.Repeat("a", maximumResponseBytes)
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
	if _, err := discovery.LedgersForAccount(
		context.Background(), walletAddress, testFloorLedger, 1000, nil, 50); err == nil {
		t.Fatal("a body larger than the cap decoded successfully; the read is unbounded")
	}
}
