package tron

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"fiatless/internal/models"
	"fiatless/internal/walletsync"
	"fiatless/pkg/services/tronscan"
)

const (
	wallet = "TWalletAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	other  = "TOtherBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
)

// trxRow renders one /api/transfer/trx row.
func trxRow(hash string, ts int64, from, to, amountSun string) string {
	return fmt.Sprintf(`{"hash":%q,"block_timestamp":%d,"from":%q,"to":%q,"amount":%q,"confirmed":true,"contract_ret":"SUCCESS","contract_type":"TransferContract"}`,
		hash, ts, from, to, amountSun)
}

// trxServer serves newest-first TRX pages honoring start_timestamp and the
// start (offset)/limit pagination, from a fixed row set.
func trxServer(t *testing.T, rows []trxFixture, pageSize int) *tronscan.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, _ := strconv.ParseInt(r.URL.Query().Get("start_timestamp"), 10, 64)
		offset, _ := strconv.Atoi(r.URL.Query().Get("start"))

		var matched []trxFixture
		for _, row := range rows {
			if start > 0 && row.ts < start {
				continue
			}
			matched = append(matched, row)
		}
		// Newest first, then apply offset + page size.
		sortDescByTS(matched)
		if offset < len(matched) {
			matched = matched[offset:]
		} else {
			matched = nil
		}
		if len(matched) > pageSize {
			matched = matched[:pageSize]
		}

		out := make([]json.RawMessage, 0, len(matched))
		for _, row := range matched {
			out = append(out, json.RawMessage(trxRow(row.hash, row.ts, row.from, row.to, row.amountSun)))
		}
		body, _ := json.Marshal(map[string]any{"total": len(rows), "data": out})
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	return tronscan.NewClient(server.URL, "", 0, nil)
}

type trxFixture struct {
	hash      string
	ts        int64
	from, to  string
	amountSun string
}

func sortDescByTS(rows []trxFixture) {
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0 && rows[j-1].ts < rows[j].ts; j-- {
			rows[j-1], rows[j] = rows[j], rows[j-1]
		}
	}
}

func trxJob(tokenID uuid.UUID) walletsync.StreamJob {
	return walletsync.StreamJob{Stream: walletsync.StreamTronTRX, WalletAddress: wallet, TokenID: tokenID, TokenDecimals: trxDecimals}
}

func newSource(client *tronscan.Client, cfg Config) *Source {
	return NewSource(uuid.New(), uuid.New(), func() ([]string, error) { return []string{wallet}, nil }, client, nil, cfg)
}

func TestFetchWindowDrainsInOnePage(t *testing.T) {
	tokenID := uuid.New()
	client := trxServer(t, []trxFixture{
		{"a", 3000, other, wallet, "2000000"}, // +2 TRX
		{"b", 2000, wallet, other, "1000000"}, // -1 TRX
	}, 50)
	src := newSource(client, Config{PageSize: 50, MaxPages: 5})

	res, err := src.FetchWindow(context.Background(), trxJob(tokenID), walletsync.Cursor{})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !res.Done {
		t.Fatal("short page must finish the window")
	}
	if res.Next.LastBlockTimestamp == nil || *res.Next.LastBlockTimestamp != 3000 {
		t.Fatalf("high-water = %v, want 3000", res.Next.LastBlockTimestamp)
	}
	if len(res.Movements) != 2 {
		t.Fatalf("movements = %d, want 2", len(res.Movements))
	}
}

func TestFetchWindowWalksBackwardAcrossPages(t *testing.T) {
	tokenID := uuid.New()
	// Six deposits at descending timestamps; pageSize 2 forces backward
	// paging by end_timestamp until the set is drained.
	var rows []trxFixture
	for i := 0; i < 6; i++ {
		rows = append(rows, trxFixture{
			hash: fmt.Sprintf("h%d", i), ts: int64(6000 - i*1000), from: other, to: wallet, amountSun: "1000000",
		})
	}
	client := trxServer(t, rows, 2)
	src := newSource(client, Config{PageSize: 2, MaxPages: 10})

	res, err := src.FetchWindow(context.Background(), trxJob(tokenID), walletsync.Cursor{})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !res.Done {
		t.Fatal("should drain the whole set within the page budget")
	}
	if len(res.Movements) != 6 {
		t.Fatalf("movements = %d, want 6 (all deposits, no gaps)", len(res.Movements))
	}
	if res.Next.LastBlockTimestamp == nil || *res.Next.LastBlockTimestamp != 6000 {
		t.Fatalf("high-water = %v, want 6000", res.Next.LastBlockTimestamp)
	}
}

func TestFetchWindowResumesWhenBudgetSpent(t *testing.T) {
	tokenID := uuid.New()
	var rows []trxFixture
	for i := 0; i < 6; i++ {
		rows = append(rows, trxFixture{
			hash: fmt.Sprintf("h%d", i), ts: int64(6000 - i*1000), from: other, to: wallet, amountSun: "1000000",
		})
	}
	client := trxServer(t, rows, 2)
	// Only 2 pages/run: the drain cannot finish in one call.
	src := newSource(client, Config{PageSize: 2, MaxPages: 2})
	job := trxJob(tokenID)

	first, err := src.FetchWindow(context.Background(), job, walletsync.Cursor{})
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if first.Done {
		t.Fatal("budget spent, must not be Done yet")
	}
	if len(first.Movements) != 4 {
		t.Fatalf("first run movements = %d, want 4", len(first.Movements))
	}
	// The high-water mark must NOT be committed mid-drain (it lives in the
	// token), so the resume window still starts from the beginning.
	if first.Next.LastBlockTimestamp != nil {
		t.Fatal("high-water committed before drain finished — would skip old rows")
	}

	second, err := src.FetchWindow(context.Background(), job, first.Next)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if !second.Done {
		t.Fatal("second run should finish the drain")
	}
	if len(second.Movements) != 2 {
		t.Fatalf("second run movements = %d, want the remaining 2", len(second.Movements))
	}
	if second.Next.LastBlockTimestamp == nil || *second.Next.LastBlockTimestamp != 6000 {
		t.Fatalf("high-water = %v, want 6000 after drain", second.Next.LastBlockTimestamp)
	}
}

func TestNormalizeTRXFiltersFeeAndReverted(t *testing.T) {
	rows := []tronscan.TRXTransfer{
		{Hash: "ok", BlockTimestamp: 100, From: other, To: wallet, Amount: "1000000", ContractRet: "SUCCESS", ContractType: "TransferContract"},
		{Hash: "fee", BlockTimestamp: 101, From: wallet, To: "", Amount: "0", ContractType: "FeeContract"},
		{Hash: "revert", BlockTimestamp: 102, From: other, To: wallet, Amount: "5", Revert: true},
		{Hash: "failed", BlockTimestamp: 103, From: other, To: wallet, Amount: "5", ContractRet: "OUT_OF_ENERGY"},
	}
	events := normalizeTRX(rows)
	// fee row is dropped in normalize; reverted/failed survive normalize but
	// are dropped by MapTransfer. Only "ok" and the two reverted rows remain
	// as events; verify fee is gone and mapping filters the rest.
	if len(events) != 3 {
		t.Fatalf("normalize kept %d events, want 3 (fee row dropped)", len(events))
	}
	controlled := func(a string) bool { return a == wallet }
	var movements int
	for _, e := range events {
		movements += len(walletsync.MapTransfer(e.ev, uuid.New(), controlled))
	}
	if movements != 1 {
		t.Fatalf("mapped %d movements, want 1 (only the successful deposit)", movements)
	}
}

func TestNormalizeTRC20ScalesAndSigns(t *testing.T) {
	rows := []tronscan.TRC20Transfer{
		{TransactionID: "d", BlockTS: 100, FromAddress: other, ToAddress: wallet, Quant: "2500000", ContractRet: "SUCCESS"},
	}
	events := normalizeTRC20(rows, 6)
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	controlled := func(a string) bool { return a == wallet }
	movements := walletsync.MapTransfer(events[0].ev, uuid.New(), controlled)
	if len(movements) != 1 || movements[0].Type != models.TransactionTypeDeposit {
		t.Fatalf("unexpected movements %+v", movements)
	}
	if !movements[0].Amount.Equal(decimal.RequireFromString("2.5")) {
		t.Fatalf("amount = %s, want 2.5", movements[0].Amount)
	}
}

func TestFetchWindowOverlapReReadsBelowCursor(t *testing.T) {
	tokenID := uuid.New()
	var capturedStart int64 = -1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedStart, _ = strconv.ParseInt(r.URL.Query().Get("start_timestamp"), 10, 64)
		_, _ = w.Write([]byte(`{"total":0,"data":[]}`))
	}))
	t.Cleanup(server.Close)
	client := tronscan.NewClient(server.URL, "", 0, nil)
	src := newSource(client, Config{PageSize: 50, MaxPages: 5, OverlapMS: 300000})

	cursorTS := int64(1_700_000_000_000)
	_, err := src.FetchWindow(context.Background(), trxJob(tokenID), walletsync.Cursor{LastBlockTimestamp: &cursorTS})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if capturedStart != cursorTS-300000 {
		t.Fatalf("start_timestamp = %d, want cursor - overlap = %d", capturedStart, cursorTS-300000)
	}
}
