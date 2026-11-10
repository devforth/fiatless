package xrpl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/chainsync/scan"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/historybackfill"
	"fiatless/pkg/httpclient"
)

// A rippled whose account_tx entries each carry meta of the given JSON; it answers at least floor entries,
// as a non-admin rippled answers limit 1 with 10.
type bulkyNode struct {
	meta  []byte
	total int
	floor int

	mu     sync.Mutex
	limits []int
}

func (n *bulkyNode) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Params []struct {
				Min    int64           `json:"ledger_index_min"`
				Max    int64           `json:"ledger_index_max"`
				Limit  int             `json:"limit"`
				Marker json.RawMessage `json:"marker"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Params) != 1 {
			t.Errorf("decode request: %v", err)
			return
		}
		params := request.Params[0]
		n.mu.Lock()
		n.limits = append(n.limits, params.Limit)
		n.mu.Unlock()
		var resume struct {
			Offset int `json:"offset"`
		}
		if len(params.Marker) > 0 {
			_ = json.Unmarshal(params.Marker, &resume)
		}
		count := min(max(params.Limit, n.floor), n.total-resume.Offset)
		// Streamed: a refused answer is never built whole on either side.
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"result":{"status":"success","ledger_index_min":%d,"ledger_index_max":%d,"transactions":[`,
			params.Min, params.Max)
		for index := range count {
			if index > 0 {
				_, _ = w.Write([]byte(","))
			}
			_, _ = fmt.Fprintf(w, `{"ledger_index":%d,"tx_json":{"TransactionType":"Payment"},"meta":`,
				800+resume.Offset+index)
			if _, err := w.Write(n.meta); err != nil {
				return
			}
			_, _ = w.Write([]byte("}"))
		}
		marker := ""
		if next := resume.Offset + count; next < n.total {
			marker = fmt.Sprintf(`,"marker":{"offset":%d}`, next)
		}
		_, _ = fmt.Fprintf(w, `]%s}}`, marker)
	}))
	t.Cleanup(server.Close)
	return server
}

func (n *bulkyNode) asked() []int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.limits)
}

// The round 22b attacker's page: path payments crossing about 3,500 offers each, all valid JSON.
func crossedOffersMeta(offers int) []byte {
	node := `{"DeletedNode":{"LedgerEntryType":"Offer","LedgerIndex":"` + strings.Repeat("AB", 32) + `"}}`
	return []byte(`{"AffectedNodes":[` + strings.TrimSuffix(strings.Repeat(node+",", offers), ",") + `]}`)
}

func paddedMeta(bytes int) []byte {
	return []byte(`{"AffectedNodes":[],"Pad":"` + strings.Repeat("A", bytes) + `"}`)
}

func sizeTestAdapter(t *testing.T, discovery Discovery) (*Adapter, historybackfill.Job) {
	t.Helper()
	adapter, blockchainID := newTestAdapter(t, discovery, &stubLedgers{
		ledgers: map[uint64]scan.BlockEnvelope[chainxrpl.Observation]{}})
	adapter.config.PageSize = defaultPageSize
	return adapter, testJob(t, blockchainID, 100000, nil)
}

// Round 22b (SOLSCAN-ND0-XRPL-HISTORY-32MIB): a valid 41.7 MiB page was cut at 32 MiB, read as a retryable
// provider failure on every attempt, and failed the wallet. The same page at half the limit fits.
func TestAnAccountTxPageOver32MiBIsReadAtHalfTheLimit(t *testing.T) {
	node := &bulkyNode{meta: crossedOffersMeta(3500), total: 100}
	server := node.serve(t)
	discovery, err := NewNodeDiscovery(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	adapter, job := sizeTestAdapter(t, discovery)

	started := time.Now()
	page, err := adapter.FetchPage(context.Background(), job)
	if err != nil {
		t.Fatalf("a valid page past 32 MiB failed the read: %v", err)
	}
	if asked := node.asked(); !slices.Equal(asked, []int{100, 50}) {
		t.Fatalf("limits asked = %v, want 100 refused by name then 50", asked)
	}
	var state cursor
	if err := json.Unmarshal(page.OpaqueCursor, &state); err != nil || string(state.Marker) != `{"offset":50}` ||
		page.Done {
		t.Fatalf("cursor = %s (done %t), want the marker after the 50 entries read", page.OpaqueCursor, page.Done)
	}
	t.Logf("41.7 MiB at limit 100 refused, then 50 entries read, in %s", time.Since(started))
}

// rippled answers a non-admin limit under 10 with 10 entries: at limit 1 the last bound still reads them.
func TestANodeThatAnswersTenAtLimitOneIsReadToTheLastBound(t *testing.T) {
	node := &bulkyNode{meta: paddedMeta(5 << 20), total: 30, floor: 10}
	server := node.serve(t)
	discovery, err := NewNodeDiscovery(server.URL, &http.Client{
		Timeout: 30 * time.Second, Transport: httpclient.NewRateLimitedTransport(5, nil)})
	if err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	page, err := discovery.LedgersForAccount(context.Background(), walletAddress, testFloorLedger, 100000, nil, 100)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("ten transactions of 5 MiB metadata each failed the read: %v", err)
	}
	if asked := node.asked(); !slices.Equal(asked, []int{100, 50, 25, 12, 6, 3, 1}) {
		t.Fatalf("limits asked = %v, want each half down to 1", asked)
	}
	if len(page.Ledgers) != 10 || page.Ledgers[9] != 809 || string(page.Marker) != `{"offset":10}` {
		t.Fatalf("page = %v marker %s, want the node's 10 entries", page.Ledgers, page.Marker)
	}
	// Seven asks per page, the costliest reading 50 MiB, at 5 a second: well inside a 10-minute attempt.
	if elapsed > historybackfill.DefaultAttemptTimeout/10 {
		t.Fatalf("the halving took %s, more than a tenth of the history attempt's %s",
			elapsed, historybackfill.DefaultAttemptTimeout)
	}
	t.Logf("50 MiB page read at limit 1 after six refusals of 32 MiB, in %s", elapsed)
}

// A broken node or proxy: no single transaction is that large, so the wallet fails by name, spending no retries.
func TestATransactionTooLargeToReadAloneFailsTheWalletByName(t *testing.T) {
	node := &bulkyNode{meta: paddedMeta(200 << 10), total: 5}
	server := node.serve(t)
	discovery, err := NewNodeDiscovery(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	discovery.pageBytes, discovery.lastPageBytes = 64<<10, 128<<10
	adapter, job := sizeTestAdapter(t, discovery)

	_, err = adapter.FetchPage(context.Background(), job)
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable || safe.Code != "history_xrpl_response_too_large" ||
		!errors.Is(err, httpclient.ErrResponseTooLarge) {
		t.Fatalf("got %v, want a permanent history_xrpl_response_too_large", err)
	}
	if asked := node.asked(); !slices.Equal(asked, []int{100, 50, 25, 12, 6, 3, 1}) {
		t.Fatalf("limits asked = %v, want each half down to 1", asked)
	}
	if !strings.Contains(err.Error(), "account_tx for "+walletAddress+" at limit 1 with more than") {
		t.Fatalf("the refusal does not name the last ask: %v", err)
	}
}

// The ledger source shares the refusal, so a ledger too large to read names the same code.
func TestALedgerTooLargeToReadFailsTheWalletByName(t *testing.T) {
	discovery := &stubDiscovery{pages: []DiscoveryPage{{Ledgers: []int64{900}}}}
	ledgers := &stubLedgers{err: &scan.ReadFailure{Reason: chainxrpl.NodeResponseTooLarge,
		Err: fmt.Errorf("XRPL node answered ledger with more than 256 MiB: %w", httpclient.ErrResponseTooLarge)}}
	adapter, blockchainID := newTestAdapter(t, discovery, ledgers)

	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable || safe.Code != "history_xrpl_response_too_large" {
		t.Fatalf("got %v, want a permanent history_xrpl_response_too_large", err)
	}
}
