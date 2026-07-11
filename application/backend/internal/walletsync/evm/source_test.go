package evm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"fiatless/internal/models"
	"fiatless/internal/walletsync"
	"fiatless/pkg/services/etherscan"
)

// wallet is a fixed address in its lowercase (provider) and EIP-55
// checksummed (ledger) forms.
const (
	walletLower    = "0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed"
	walletChecksum = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	otherAddr      = "0x1111111111111111111111111111111111111111"
)

func testSource(t *testing.T, cfg Config, handler http.HandlerFunc) *Source {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := etherscan.NewClient(server.URL, "k", 0, nil)
	return NewSource(
		1,
		uuid.New(),
		func() ([]string, error) { return []string{walletChecksum}, nil },
		func(context.Context) (uint64, error) { return 1000, nil },
		client,
		nil, // repos unused by FetchWindow
		cfg,
	)
}

func nativeJob(tokenID uuid.UUID) walletsync.StreamJob {
	return walletsync.StreamJob{
		Stream:        walletsync.StreamEVMTxList,
		WalletAddress: walletChecksum,
		TokenID:       tokenID,
		TokenDecimals: 18,
	}
}

func rowsJSON(rows ...string) string {
	out := "["
	for i, r := range rows {
		if i > 0 {
			out += ","
		}
		out += r
	}
	return out + "]"
}

func row(block int64, hash, from, to, valueWei string) string {
	return fmt.Sprintf(`{"blockNumber":"%d","timeStamp":"1700000000","hash":%q,"from":%q,"to":%q,"value":%q,"gasUsed":"21000","gasPrice":"1000000000","isError":"0","txreceipt_status":"1"}`,
		block, hash, from, to, valueWei)
}

func TestFetchWindowConsumesWholeWindow(t *testing.T) {
	tokenID := uuid.New()
	src := testSource(t, Config{Confirmations: 100, PageSize: 10, MaxPages: 3}, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("endblock"); got != "900" {
			t.Errorf("endblock = %s, want 900 (latest 1000 - 100 confirmations)", got)
		}
		// One deposit row: fewer rows than the page size ends the window.
		_, _ = fmt.Fprintf(w, `{"status":"1","message":"OK","result":%s}`,
			rowsJSON(row(500, "0xdep", otherAddr, walletLower, "2000000000000000000")))
	})

	res, err := src.FetchWindow(context.Background(), nativeJob(tokenID), walletsync.Cursor{})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !res.Done {
		t.Fatal("short page must finish the window")
	}
	if res.Next.LastBlockNumber == nil || *res.Next.LastBlockNumber != 900 {
		t.Fatalf("cursor = %v, want safe head 900", res.Next.LastBlockNumber)
	}
	if len(res.Movements) != 1 {
		t.Fatalf("movements = %d, want 1", len(res.Movements))
	}
	m := res.Movements[0]
	if m.LedgerAddress != walletChecksum {
		t.Fatalf("ledger address = %q, want checksummed %q", m.LedgerAddress, walletChecksum)
	}
	if !m.Amount.Equal(decimal.RequireFromString("2")) || m.Type != models.TransactionTypeDeposit {
		t.Fatalf("unexpected movement %+v", m)
	}
	if m.BlockTime == nil {
		t.Fatal("block time not decoded")
	}
}

func TestFetchWindowPartialBudgetResumesBeforeLastBlock(t *testing.T) {
	tokenID := uuid.New()
	src := testSource(t, Config{Confirmations: 0, PageSize: 2, MaxPages: 2}, func(w http.ResponseWriter, r *http.Request) {
		// Every page is full, so the source runs out of page budget.
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		base := int64(page * 10)
		_, _ = fmt.Fprintf(w, `{"status":"1","message":"OK","result":%s}`,
			rowsJSON(
				row(base, fmt.Sprintf("0xa%d", page), otherAddr, walletLower, "1000000000000000000"),
				row(base+1, fmt.Sprintf("0xb%d", page), otherAddr, walletLower, "1000000000000000000"),
			))
	})

	res, err := src.FetchWindow(context.Background(), nativeJob(tokenID), walletsync.Cursor{})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if res.Done {
		t.Fatal("full pages with spent budget must not be Done")
	}
	// Last row was block 21; its block may be split across the page
	// boundary, so the cursor resumes just before it.
	if res.Next.LastBlockNumber == nil || *res.Next.LastBlockNumber != 20 {
		t.Fatalf("cursor = %v, want 20", res.Next.LastBlockNumber)
	}
	if len(res.Movements) != 4 {
		t.Fatalf("movements = %d, want 4", len(res.Movements))
	}
}

func TestFetchWindowNothingNewIsDone(t *testing.T) {
	tokenID := uuid.New()
	calls := 0
	src := testSource(t, Config{Confirmations: 100, PageSize: 10, MaxPages: 3}, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = fmt.Fprint(w, `{"status":"1","message":"OK","result":[]}`)
	})

	cursorAtHead := int64(900)
	res, err := src.FetchWindow(context.Background(), nativeJob(tokenID), walletsync.Cursor{LastBlockNumber: &cursorAtHead})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !res.Done || calls != 0 {
		t.Fatalf("cursor at safe head must be Done without API calls (done=%v calls=%d)", res.Done, calls)
	}
}

func TestNormalizeRowsFiltersAndSigns(t *testing.T) {
	tokenID := uuid.New()
	job := nativeJob(tokenID)

	rows := []etherscan.Transaction{
		// Outgoing: debit with fee.
		{BlockNumber: "10", TimeStamp: "1700000000", Hash: "0xout", From: walletLower, To: otherAddr, Value: "3000000000000000000", GasUsed: "21000", GasPrice: "1000000000"},
		// Reverted: dropped.
		{BlockNumber: "11", Hash: "0xrev", From: otherAddr, To: walletLower, Value: "1", IsError: "1"},
		// Zero value: dropped.
		{BlockNumber: "12", Hash: "0xzero", From: otherAddr, To: walletLower, Value: "0"},
		// Not our wallet on either side: dropped.
		{BlockNumber: "13", Hash: "0xother", From: otherAddr, To: otherAddr, Value: "5"},
	}

	movements, maxBlock, err := normalizeRows(job, rows)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if maxBlock != 13 {
		t.Fatalf("maxBlock = %d, want 13", maxBlock)
	}
	if len(movements) != 1 {
		t.Fatalf("movements = %d, want 1", len(movements))
	}
	m := movements[0]
	if m.Type != models.TransactionTypeWithdraw || !m.Amount.Equal(decimal.RequireFromString("-3")) {
		t.Fatalf("unexpected movement %+v", m)
	}
	if !m.Fee.Equal(decimal.RequireFromString("0.000021")) {
		t.Fatalf("fee = %s, want 0.000021 (21000 * 1 gwei)", m.Fee)
	}
}

func TestConfigCapsPagesToEtherscanWindow(t *testing.T) {
	cfg := Config{PageSize: 1000, MaxPages: 50}.withDefaults()
	if cfg.MaxPages != 10 {
		t.Fatalf("MaxPages = %d, want 10 (10000 / 1000)", cfg.MaxPages)
	}
}
