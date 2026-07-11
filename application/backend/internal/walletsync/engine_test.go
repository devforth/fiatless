package walletsync_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/walletsync"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// fakeSource scripts FetchWindow results per job stream: each call consumes
// the next WindowResult (or fails with err).
type fakeSource struct {
	blockchainID uuid.UUID
	jobs         []walletsync.StreamJob
	windows      map[walletsync.Stream][]scriptedWindow
	calls        map[walletsync.Stream]int
}

type scriptedWindow struct {
	res walletsync.WindowResult
	err error
}

func (f *fakeSource) Provider() walletsync.Provider { return "fake" }
func (f *fakeSource) BlockchainID() uuid.UUID       { return f.blockchainID }
func (f *fakeSource) Jobs(context.Context) ([]walletsync.StreamJob, error) {
	return f.jobs, nil
}

func (f *fakeSource) FetchWindow(_ context.Context, job walletsync.StreamJob, _ walletsync.Cursor) (walletsync.WindowResult, error) {
	if f.calls == nil {
		f.calls = make(map[walletsync.Stream]int)
	}
	script := f.windows[job.Stream]
	i := f.calls[job.Stream]
	f.calls[job.Stream]++
	if i >= len(script) {
		return walletsync.WindowResult{Done: true}, nil
	}
	return script[i].res, script[i].err
}

type fixture struct {
	db      *gorm.DB
	repos   *repositories.Repositories
	tokenID uuid.UUID
	bcID    uuid.UUID
}

func setup(t *testing.T) fixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	coinID, chainID := uuid.New(), uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "sync-test-coin", Name: "Sync", Symbol: "SYN", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed coin: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: "sync-test-chain", Name: "Sync", Symbol: "SYN", IsActive: true,
	}).Error; err != nil {
		t.Fatalf("seed chain: %v", err)
	}
	bcID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: bcID, ChainID: chainID, Name: "Sync", Symbol: "SYN", Network: "MAINNET",
	}).Error; err != nil {
		t.Fatalf("seed blockchain: %v", err)
	}
	tokenID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Token{
		ID: tokenID, CoinID: coinID, Name: "Sync", Symbol: "SYN", BlockchainID: bcID, Decimals: 6,
	}).Error; err != nil {
		t.Fatalf("seed token: %v", err)
	}
	return fixture{db: db, repos: repositories.NewRepositories(db), tokenID: tokenID, bcID: bcID}
}

func (f fixture) balance(t *testing.T, addr string) string {
	t.Helper()
	bal, err := f.repos.Wallet.Balance(context.Background(), addr, f.tokenID)
	if err != nil {
		t.Fatalf("balance(%s): %v", addr, err)
	}
	return bal.String()
}

func (f fixture) cursor(t *testing.T, stream string) models.WalletSyncCursor {
	t.Helper()
	var out models.WalletSyncCursor
	if err := f.db.First(&out, "stream = ?", stream).Error; err != nil {
		t.Fatalf("load cursor %s: %v", stream, err)
	}
	return out
}

func block(n int64) *int64 { return &n }

func TestEngineRunOncePersistsAndAdvances(t *testing.T) {
	f := setup(t)
	const wallet = "0xWalletA"
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	src := &fakeSource{
		blockchainID: f.bcID,
		jobs: []walletsync.StreamJob{{
			Stream: "evm_txlist", WalletAddress: wallet, TokenID: f.tokenID, TokenDecimals: 6,
		}},
		windows: map[walletsync.Stream][]scriptedWindow{
			"evm_txlist": {{
				res: walletsync.WindowResult{
					Movements: []walletsync.Movement{
						{TxID: "tx-1", TokenID: f.tokenID, LedgerAddress: wallet, Amount: decimal.RequireFromString("25"), Type: models.TransactionTypeDeposit, BlockTime: &ts},
						{TxID: "tx-2", TokenID: f.tokenID, LedgerAddress: wallet, Amount: decimal.RequireFromString("-10"), Type: models.TransactionTypeWithdraw},
					},
					Next: walletsync.Cursor{LastBlockNumber: block(120)},
					Done: true,
				},
			}},
		},
	}

	engine := walletsync.NewEngine(f.repos, walletsync.DefaultLimits())
	if err := engine.RunOnce(context.Background(), src); err != nil {
		t.Fatalf("run once: %v", err)
	}

	if got := f.balance(t, wallet); got != "15" {
		t.Fatalf("balance = %s, want 15", got)
	}
	cur := f.cursor(t, "evm_txlist")
	if cur.LastBlockNumber == nil || *cur.LastBlockNumber != 120 {
		t.Fatalf("cursor block = %v, want 120", cur.LastBlockNumber)
	}
	if cur.LastSyncedAt == nil {
		t.Fatal("last_synced_at not stamped")
	}
	if cur.BackfillCompletedAt == nil {
		t.Fatal("Done window must mark backfill completed")
	}

	// Re-running with the same scripted rows must not double-count: the
	// ledger insert is idempotent and the cursor merge is forward-only.
	src.calls = nil
	if err := engine.RunOnce(context.Background(), src); err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if got := f.balance(t, wallet); got != "15" {
		t.Fatalf("balance after replay = %s, want 15", got)
	}

	// The deposit row carries the provider timestamp as CreatedAt.
	var dep models.Transaction
	if err := f.db.First(&dep, "tx_id = ?", "tx-1").Error; err != nil {
		t.Fatalf("load tx-1: %v", err)
	}
	if !dep.CreatedAt.Equal(ts) {
		t.Fatalf("tx-1 created_at = %s, want %s", dep.CreatedAt, ts)
	}
}

func TestEngineRecordsErrorAndContinuesOtherJobs(t *testing.T) {
	f := setup(t)
	boom := errors.New("provider exploded")

	src := &fakeSource{
		blockchainID: f.bcID,
		jobs: []walletsync.StreamJob{
			{Stream: "evm_txlist", WalletAddress: "0xBad", TokenID: f.tokenID},
			{Stream: "evm_tokentx", WalletAddress: "0xGood", TokenID: f.tokenID, TokenContract: strptr("0xc")},
		},
		windows: map[walletsync.Stream][]scriptedWindow{
			"evm_txlist": {{err: boom}},
			"evm_tokentx": {{
				res: walletsync.WindowResult{
					Movements: []walletsync.Movement{
						{TxID: "tx-good", TokenID: f.tokenID, LedgerAddress: "0xGood", Amount: decimal.RequireFromString("7"), Type: models.TransactionTypeDeposit},
					},
					Next: walletsync.Cursor{LastBlockNumber: block(5)},
					Done: true,
				},
			}},
		},
	}

	engine := walletsync.NewEngine(f.repos, walletsync.DefaultLimits())
	err := engine.RunOnce(context.Background(), src)
	if err == nil || !errors.Is(err, boom) {
		t.Fatalf("run must surface the provider error, got %v", err)
	}

	// The failing stream recorded its error without progress...
	bad := f.cursor(t, "evm_txlist")
	if bad.LastError == nil || *bad.LastError != boom.Error() {
		t.Fatalf("bad cursor error = %v", bad.LastError)
	}
	if bad.LastSyncedAt != nil {
		t.Fatal("failed stream must not stamp last_synced_at")
	}
	// ...and the healthy stream still ran.
	if got := f.balance(t, "0xGood"); got != "7" {
		t.Fatalf("good wallet balance = %s, want 7", got)
	}
}

func TestEngineBackfillWalletLoopsUntilDone(t *testing.T) {
	f := setup(t)
	const wallet = "0xNewWallet"

	// Three windows: two partial pages then a Done page — the shape of a
	// fresh wallet's full-history download.
	src := &fakeSource{
		blockchainID: f.bcID,
		jobs: []walletsync.StreamJob{
			{Stream: "evm_txlist", WalletAddress: wallet, TokenID: f.tokenID},
			{Stream: "evm_txlist", WalletAddress: "0xOtherWallet", TokenID: f.tokenID},
		},
		windows: map[walletsync.Stream][]scriptedWindow{
			"evm_txlist": {
				{res: walletsync.WindowResult{
					Movements: []walletsync.Movement{{TxID: "h1", TokenID: f.tokenID, LedgerAddress: wallet, Amount: decimal.RequireFromString("1"), Type: models.TransactionTypeDeposit}},
					Next:      walletsync.Cursor{LastBlockNumber: block(10)},
				}},
				{res: walletsync.WindowResult{
					Movements: []walletsync.Movement{{TxID: "h2", TokenID: f.tokenID, LedgerAddress: wallet, Amount: decimal.RequireFromString("2"), Type: models.TransactionTypeDeposit}},
					Next:      walletsync.Cursor{LastBlockNumber: block(20)},
				}},
				{res: walletsync.WindowResult{
					Movements: []walletsync.Movement{{TxID: "h3", TokenID: f.tokenID, LedgerAddress: wallet, Amount: decimal.RequireFromString("3"), Type: models.TransactionTypeDeposit}},
					Next:      walletsync.Cursor{LastBlockNumber: block(30)},
					Done:      true,
				}},
			},
		},
	}

	engine := walletsync.NewEngine(f.repos, walletsync.DefaultLimits())
	if err := engine.BackfillWallet(context.Background(), src, wallet); err != nil {
		t.Fatalf("backfill: %v", err)
	}

	if got := f.balance(t, wallet); got != "6" {
		t.Fatalf("backfilled balance = %s, want 6", got)
	}
	// Only the target wallet's job ran: the scripted windows were consumed by
	// it alone, and the other wallet has no cursor row.
	var count int64
	if err := f.db.Model(&models.WalletSyncCursor{}).Count(&count).Error; err != nil {
		t.Fatalf("count cursors: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 cursor row (target wallet only), got %d", count)
	}
	cur := f.cursor(t, "evm_txlist")
	if cur.WalletAddress != wallet {
		t.Fatalf("cursor wallet = %s", cur.WalletAddress)
	}
	if cur.BackfillCompletedAt == nil {
		t.Fatal("backfill completion not marked")
	}
	if cur.LastBlockNumber == nil || *cur.LastBlockNumber != 30 {
		t.Fatalf("cursor block = %v, want 30", cur.LastBlockNumber)
	}

	// A wallet the source doesn't know is a hard error (mis-wired trigger).
	if err := engine.BackfillWallet(context.Background(), src, "0xUnknown"); err == nil {
		t.Fatal("backfill of unknown wallet must fail")
	}
}

func TestEngineCursorNeverRegresses(t *testing.T) {
	f := setup(t)
	const wallet = "0xWalletR"

	src := &fakeSource{
		blockchainID: f.bcID,
		jobs: []walletsync.StreamJob{{
			Stream: "evm_txlist", WalletAddress: wallet, TokenID: f.tokenID,
		}},
		windows: map[walletsync.Stream][]scriptedWindow{
			"evm_txlist": {
				{res: walletsync.WindowResult{Next: walletsync.Cursor{LastBlockNumber: block(100)}, Done: true}},
				// A later run reports a stale position (overlapping backfill,
				// provider reorg quirk...) — it must not move the cursor back.
				{res: walletsync.WindowResult{Next: walletsync.Cursor{LastBlockNumber: block(40)}, Done: true}},
			},
		},
	}

	engine := walletsync.NewEngine(f.repos, walletsync.DefaultLimits())
	if err := engine.RunOnce(context.Background(), src); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if err := engine.RunOnce(context.Background(), src); err != nil {
		t.Fatalf("second run: %v", err)
	}
	cur := f.cursor(t, "evm_txlist")
	if cur.LastBlockNumber == nil || *cur.LastBlockNumber != 100 {
		t.Fatalf("cursor regressed: %v, want 100", cur.LastBlockNumber)
	}
}

func strptr(s string) *string { return &s }
