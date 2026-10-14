package tron

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/historybackfill"
	"fiatless/pkg/services/tronscan"
)

type stubTronscan struct {
	trx    tronscan.TransactionPage
	trc20  tronscan.TRC20Page
	latest int64
}

func (s *stubTronscan) LatestBlock(context.Context) (int64, error) {
	return s.latest, nil
}

func (s *stubTronscan) ListTransactions(
	context.Context, string, int64, int64, int, int,
) (tronscan.TransactionPage, error) {
	return s.trx, nil
}

func (s *stubTronscan) ListTRC20Transfers(
	context.Context, string, string, int64, int64, int, int,
) (tronscan.TRC20Page, error) {
	return s.trc20, nil
}

func TestDiscoveryReportsTronscansNewestBlockAsItsTip(t *testing.T) {
	discovery, err := NewTronscanDiscovery(&stubTronscan{latest: 71248949}, "")
	if err != nil {
		t.Fatalf("compose discovery: %v", err)
	}
	tip, err := discovery.IndexedThrough(context.Background())
	if err != nil || tip != 71248949 {
		t.Fatalf("tip = %d (err %v), want Tronscan's newest block 71248949", tip, err)
	}
}

// Total must come from the envelope and Rows must count unfiltered rows; 3 rows, 2 with a block, and
// a total of 9 keep every count distinct.
func TestDiscoveryReportsRowsAndTotalUnjudged(t *testing.T) {
	client := &stubTronscan{
		trx: tronscan.TransactionPage{Total: 9, Rows: []tronscan.TransactionRow{
			{Block: 11}, {Block: 0}, {Block: 12},
		}},
		trc20: tronscan.TRC20Page{Total: 9, Transfers: []tronscan.TRC20Transfer{
			{Block: 21}, {Block: 0}, {Block: 22},
		}},
	}
	discovery, err := NewTronscanDiscovery(client, "")
	if err != nil {
		t.Fatalf("compose discovery: %v", err)
	}

	for _, walk := range []struct {
		name   string
		blocks []int64
		call   func() (DiscoveryPage, error)
	}{
		{name: "trx", blocks: []int64{11, 12}, call: func() (DiscoveryPage, error) {
			return discovery.BlocksForAddress(context.Background(), "TAddr", 0, 5)
		}},
		{name: "trc20", blocks: []int64{21, 22}, call: func() (DiscoveryPage, error) {
			return discovery.BlocksForToken(context.Background(), "TAddr", "TContract", 0, 5)
		}},
	} {
		t.Run(walk.name, func(t *testing.T) {
			page, err := walk.call()
			if err != nil {
				t.Fatalf("discover: %v", err)
			}
			if page.Total != 9 {
				t.Fatalf("Total = %d, want the endpoint's reported 9; a total derived "+
					"from the returned rows can never contradict them, which makes "+
					"verifyWalkCoverage a no-op and re-opens the truncated-walk hole",
					page.Total)
			}
			if page.Rows != 3 {
				t.Fatalf("Rows = %d, want 3 — every row the endpoint returned, including "+
					"the one carrying no block number, because Tronscan's `start` is a ROW "+
					"offset and a filtered count understates the walk's position", page.Rows)
			}
			if len(page.Blocks) != len(walk.blocks) {
				t.Fatalf("Blocks = %v, want %v", page.Blocks, walk.blocks)
			}
			for i, block := range walk.blocks {
				if page.Blocks[i] != block {
					t.Fatalf("Blocks = %v, want %v", page.Blocks, walk.blocks)
				}
			}
			if !page.Exhausted {
				t.Fatal("3 rows against a limit of 5 is a short page; the walk must end")
			}
		})
	}
}

// An error answered with HTTP 200 names no rows and no count; the walk retries instead of reading an empty history.
func TestAnErrorBodyFromTronscanNeverCompletesAWalk(t *testing.T) {
	for _, walk := range []struct {
		name      string
		contracts []string
		cursor    json.RawMessage
	}{
		{"trx", nil, nil},
		{"trc20", []string{usdtContract}, tokenWalkStart},
	} {
		t.Run(walk.name, func(t *testing.T) {
			index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/block" {
					_, _ = w.Write([]byte(`{"data":[{"number":5000}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"Error":"request rate exceeded the allowed_rps(5)"}`))
			}))
			defer index.Close()
			discovery, err := NewTronscanDiscovery(tronscan.NewClient(index.URL, "", 0, nil), tronscanUnavailable)
			if err != nil {
				t.Fatal(err)
			}
			adapter, blockchainID := newPagedTestAdapter(t, discovery,
				&stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}, walk.contracts)
			page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, walk.cursor))
			safe := &historybackfill.SafeError{}
			if !errors.As(err, &safe) || safe.Code != "history_tron_provider_unavailable" || !safe.Retryable ||
				!errors.Is(err, tronscan.ErrNotAPage) || page.Done || safe.Diagnostic != tronscanUnavailable {
				t.Fatalf("got page %+v err %v (diagnostic %q), want a retryable history_tron_provider_unavailable "+
					"refusal naming Tronscan", page, err, safe.Diagnostic)
			}
		})
	}
}

const tronscanUnavailable = `the Tronscan request to TRONSCAN_BASE_URL (host "tronscan.test") failed`

// The node reads the blocks Tronscan named: its failure is the same code, but never in Tronscan's name.
func TestANodeFailureIsNotBlamedOnTronscan(t *testing.T) {
	discovery, err := NewTronscanDiscovery(&stubTronscan{latest: 5000, trx: tronscan.TransactionPage{
		Total: 1, Rows: []tronscan.TransactionRow{{Block: 900}},
	}}, tronscanUnavailable)
	if err != nil {
		t.Fatal(err)
	}
	adapter, blockchainID := newPagedTestAdapter(t, discovery,
		&stubBlocks{err: errors.New("GetBlockByNum2: node unavailable")}, nil)
	_, err = adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	safe := &historybackfill.SafeError{}
	if !errors.As(err, &safe) || safe.Code != "history_tron_provider_unavailable" || safe.Diagnostic != "" {
		t.Fatalf("a node failure surfaced as %v (diagnostic %q), want the plain provider code", err, safe.Diagnostic)
	}
}
