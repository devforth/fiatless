package tron

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/services/tronscan"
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

// A window reaches Tronscan as end_timestamp; the page names its oldest block time and how many rows share it.
func TestDiscoveryAsksAWindowAndNamesItsOldestBlock(t *testing.T) {
	var asked []string
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path+" start="+r.URL.Query().Get("start_timestamp")+
			" end="+r.URL.Query().Get("end_timestamp"))
		if strings.HasSuffix(r.URL.Path, "/api/transaction") {
			_, _ = w.Write([]byte(`{"total":7,"data":[{"block":12,"timestamp":36000},` +
				`{"block":11,"timestamp":33000},{"block":11,"timestamp":33000}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"total":10000,"token_transfers":[{"block":22,"block_ts":66000},` +
			`{"block":21,"block_ts":63000}]}`))
	}))
	defer index.Close()
	discovery, err := NewTronscanDiscovery(tronscan.NewClient(index.URL, "", 0, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	trx, err := discovery.BlocksForAddress(ctx, walletAddress, 36000, 0, 50)
	if err != nil || trx.Oldest != 33000 || trx.OldestRows != 2 || trx.Rows != 3 {
		t.Fatalf("TRX page %+v err %v, want oldest 33000 shared by 2 of 3 rows", trx, err)
	}
	token, err := discovery.BlocksForToken(ctx, walletAddress, usdtContract, 0, 0, 50)
	if err != nil || token.Oldest != 63000 || token.OldestRows != 1 {
		t.Fatalf("TRC-20 page %+v err %v, want oldest 63000 on 1 row", token, err)
	}
	if want := []string{"/api/transaction start= end=36000", "/api/token_trc20/transfers start= end="}; strings.Join(
		asked, "|") != strings.Join(want, "|") {
		t.Fatalf("asked %q, want %q", asked, want)
	}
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
			return discovery.BlocksForAddress(context.Background(), "TAddr", 0, 0, 5)
		}},
		{name: "trc20", blocks: []int64{21, 22}, call: func() (DiscoveryPage, error) {
			return discovery.BlocksForToken(context.Background(), "TAddr", "TContract", 0, 0, 5)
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
				!safe.BackPressure || !errors.Is(err, tronscan.ErrNotAPage) || page.Done ||
				safe.Diagnostic != tronscanUnavailable {
				t.Fatalf("got page %+v err %v (diagnostic %q), want a retryable history_tron_provider_unavailable "+
					"refusal naming Tronscan", page, err, safe.Diagnostic)
			}
		})
	}
}

const tronscanUnavailable = `the Tronscan request to TRONSCAN_BASE_URL (host "tronscan.test") failed`

// The node reads the blocks Tronscan named: its failure is the same code, but never in Tronscan's name, and it
// spends an attempt, since a node that cannot serve the range is an operator's decision.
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
	if !errors.As(err, &safe) || safe.Code != "history_tron_provider_unavailable" || safe.Diagnostic != "" ||
		safe.BackPressure {
		t.Fatalf("a node failure surfaced as %v (diagnostic %q, back-pressure %v), want the plain provider code",
			err, safe.Diagnostic, safe.BackPressure)
	}
}

type failingTronscan struct{ err error }

func (f failingTronscan) LatestBlock(context.Context) (int64, error) { return 0, f.err }

func (f failingTronscan) ListTransactions(
	context.Context, string, int64, int64, int, int,
) (tronscan.TransactionPage, error) {
	return tronscan.TransactionPage{}, f.err
}

func (f failingTronscan) ListTRC20Transfers(
	context.Context, string, string, int64, int64, int, int,
) (tronscan.TRC20Page, error) {
	return tronscan.TRC20Page{}, f.err
}

// Whatever keeps Tronscan from answering (a 4xx, 5xx or 429, a refused connection, TLS, its client's timeout) is
// back-pressure naming the setting's host on all three reads; only our own cancellation is not.
func TestEveryTronscanFailureIsBackPressureNamingTheHost(t *testing.T) {
	status := func(code int) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"Error":"refused"}`, code)
		}))
		t.Cleanup(server.Close)
		return server
	}
	hanging := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(hanging.Close)
	// The error tronscan.Client returns when its own timeout fires: it reads as context.DeadlineExceeded.
	answer, timeout := (&http.Client{Timeout: 20 * time.Millisecond}).Get(hanging.URL)
	if answer != nil {
		answer.Body.Close()
	}
	if !errors.Is(timeout, context.DeadlineExceeded) {
		t.Fatalf("a client timeout reads as %v; this case no longer tests the trap it names", timeout)
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	plain := status(http.StatusOK)

	// An answer's status is named beside the host; a failure with no answer names the host alone.
	clients := map[string]struct {
		client TronscanClient
		status int
	}{
		"401":                {tronscan.NewClient(status(http.StatusUnauthorized).URL, "key-secret", 0, nil), 401},
		"403":                {tronscan.NewClient(status(http.StatusForbidden).URL, "key-secret", 0, nil), 403},
		"429":                {tronscan.NewClient(status(http.StatusTooManyRequests).URL, "key-secret", 0, nil), 429},
		"500":                {tronscan.NewClient(status(http.StatusInternalServerError).URL, "key-secret", 0, nil), 500},
		"502":                {tronscan.NewClient(status(http.StatusBadGateway).URL, "key-secret", 0, nil), 502},
		"refused connection": {tronscan.NewClient(closed.URL, "key-secret", 0, nil), 0},
		"TLS to plain HTTP": {tronscan.NewClient(
			strings.Replace(plain.URL, "http://", "https://", 1), "key-secret", 0, nil), 0},
		"client timeout": {failingTronscan{err: fmt.Errorf("tronscan /api/transaction: %w", timeout)}, 0},
	}
	// Closed once the others hold their ports: a server made after it may take its port and answer.
	closed.Close()
	for name, tc := range clients {
		t.Run(name, func(t *testing.T) {
			discovery, err := NewTronscanDiscovery(tc.client, tronscanUnavailable)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			for read, call := range map[string]func() error{
				"/api/block":       func() error { _, err := discovery.IndexedThrough(ctx); return err },
				"/api/transaction": func() error { _, err := discovery.BlocksForAddress(ctx, walletAddress, 0, 0, 50); return err },
				"/api/token_trc20/transfers": func() error {
					_, err := discovery.BlocksForToken(ctx, walletAddress, usdtContract, 0, 0, 50)
					return err
				},
			} {
				want := tronscanUnavailable
				if tc.status != 0 {
					want += fmt.Sprintf("; Tronscan answered HTTP %d for %s", tc.status, read)
				}
				err := call()
				safe := &historybackfill.SafeError{}
				if !errors.As(err, &safe) || safe.Code != "history_tron_provider_unavailable" || !safe.Retryable ||
					!safe.BackPressure || safe.Diagnostic != want {
					t.Fatalf("%s read: %v (diagnostic %q), want back-pressure history_tron_provider_unavailable naming %q",
						read, err, safe.Diagnostic, want)
				}
			}
		})
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	discovery, err := NewTronscanDiscovery(tronscan.NewClient(plain.URL, "", 0, nil), tronscanUnavailable)
	if err != nil {
		t.Fatal(err)
	}
	_, err = discovery.BlocksForAddress(cancelled, walletAddress, 0, 0, 50)
	var safe *historybackfill.SafeError
	if err == nil || errors.As(err, &safe) {
		t.Fatalf("a read our own cancellation cut is %v, want it left to the worker as a cancellation", err)
	}
}
