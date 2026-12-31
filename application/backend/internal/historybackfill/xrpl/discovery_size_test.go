package xrpl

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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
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

// The live heap's peak above where it stood, sampled while read runs.
func livePeak(read func()) uint64 {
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
	read()
	close(stop)
	<-sampled
	return max(peak.Load(), base) - base
}

// A valid 41.7 MiB page was cut at 32 MiB, then asked again at half
// the limit. Read a transaction at a time, it is read in one ask, in memory of one transaction.
func TestAnAccountTxPageOfAnySizeIsReadInOneAsk(t *testing.T) {
	node := &bulkyNode{meta: crossedOffersMeta(3500), total: 100}
	server := node.serve(t)
	discovery, err := NewNodeDiscovery(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	adapter, job := sizeTestAdapter(t, discovery)

	var page historybackfill.Page
	started := time.Now()
	peak := livePeak(func() { page, err = adapter.FetchPage(context.Background(), job) })
	if err != nil || !page.Done {
		t.Fatalf("a valid 41.7 MiB page = done %t, %v; want it read whole", page.Done, err)
	}
	if asked := node.asked(); !slices.Equal(asked, []int{100}) {
		t.Fatalf("limits asked = %v, want the page read at its limit once", asked)
	}
	if peak > 16<<20 {
		t.Fatalf("the live heap rose %d MiB reading the page: more than one transaction was held", peak>>20)
	}
	t.Logf("41.7 MiB at limit 100 read in one ask in %s, live heap +%d MiB", time.Since(started), peak>>20)
}

// rippled answers a non-admin limit under 10 with 10 entries; 30 of 5 MiB metadata each are 150 MiB, which a
// whole-body read refused six times a page. Read a transaction at a time, they are read in one ask.
func TestAPageOfMaximalMetadataIsReadInOneAsk(t *testing.T) {
	node := &bulkyNode{meta: paddedMeta(5 << 20), total: 30, floor: 10}
	server := node.serve(t)
	discovery, err := NewNodeDiscovery(server.URL, &http.Client{Transport: httpclient.NewRateLimitedTransport(5, nil)})
	if err != nil {
		t.Fatal(err)
	}

	var page DiscoveryPage
	started := time.Now()
	peak := livePeak(func() {
		page, err = discovery.LedgersForAccount(context.Background(), walletAddress, testFloorLedger, 100000, nil, 100)
	})
	elapsed := time.Since(started)
	if err != nil || len(page.Ledgers) != 30 || page.Ledgers[29] != 829 || len(page.Marker) != 0 {
		t.Fatalf("page = %v marker %s, %v; want the node's 30 entries", page.Ledgers, page.Marker, err)
	}
	if asked := node.asked(); !slices.Equal(asked, []int{100}) {
		t.Fatalf("limits asked = %v, want the page read at its limit once", asked)
	}
	if peak > 64<<20 {
		t.Fatalf("the live heap rose %d MiB reading 150 MiB: more than one transaction was held", peak>>20)
	}
	t.Logf("150 MiB page read in one ask in %s, live heap +%d MiB", elapsed, peak>>20)
}

// A broken node or proxy: no single transaction is that large, so the wallet fails by name, spending no retries.
func TestATransactionTooLargeToReadAloneFailsTheWalletByName(t *testing.T) {
	node := &bulkyNode{meta: paddedMeta(200 << 10), total: 5}
	server := node.serve(t)
	discovery, err := NewNodeDiscovery(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	discovery.valueBytes = 64 << 10
	adapter, job := sizeTestAdapter(t, discovery)

	_, err = adapter.FetchPage(context.Background(), job)
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable || safe.Code != "history_xrpl_response_too_large" ||
		!errors.Is(err, httpclient.ErrResponseTooLarge) {
		t.Fatalf("got %v, want a permanent history_xrpl_response_too_large", err)
	}
	if asked := node.asked(); !slices.Equal(asked, []int{100}) {
		t.Fatalf("limits asked = %v, want one", asked)
	}
	if !strings.Contains(err.Error(), "account_tx for "+walletAddress+" at limit 100 with more than") {
		t.Fatalf("the refusal does not name the ask: %v", err)
	}
}

// More rows than any node serves a page is a broken node: refused by name, kept from growing without end.
func TestAPageListingMoreRowsThanAnyNodeServesFailsTheWalletByName(t *testing.T) {
	for _, rows := range []int{maximumPageRows, maximumPageRows + 1} {
		node := &bulkyNode{meta: []byte(`{}`), total: rows, floor: rows}
		server := node.serve(t)
		discovery, err := NewNodeDiscovery(server.URL, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		adapter, job := sizeTestAdapter(t, discovery)
		_, err = adapter.FetchPage(context.Background(), job)
		var safe *historybackfill.SafeError
		refused := errors.As(err, &safe) && !safe.Retryable && safe.Code == "history_xrpl_response_too_large" &&
			errors.Is(err, httpclient.ErrTooManyRows)
		if refused != (rows > maximumPageRows) || (!refused && err != nil) {
			t.Fatalf("a page of %d rows = %v; want it refused by name only past %d", rows, err, maximumPageRows)
		}
	}
}

// A connection broken after the most rows a page holds is a failed read, not a row too many.
func TestAPageCutAfterItsLastRowIsAFailedRead(t *testing.T) {
	broken := errors.New("connection reset")
	page := `{"transactions":[` + strings.TrimSuffix(strings.Repeat(`{"ledger_index":800},`, maximumPageRows), ",")
	err := readAccountTx(httpclient.NewJSONStream(io.MultiReader(strings.NewReader(page), iotest.ErrReader(broken)),
		1<<20), walletAddress, &accountTxResult{})
	if !errors.Is(err, broken) {
		t.Fatalf("a page cut after %d rows = %v, want the broken connection", maximumPageRows, err)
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
