package tron

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A Tronscan index that moves one step per call, so what a page holds depends on when it was read.
type laggingIndex struct {
	blocks   []int64 // this wallet's token rows, newest first
	trx      []int64 // this wallet's transaction rows, newest first
	indexed  []int64 // the index's tip at each successive call; the last one holds
	calls    int
	tipReads int
	pages    int
}

func (l *laggingIndex) tick() int64 {
	tip := l.indexed[min(l.calls, len(l.indexed)-1)]
	l.calls++
	return tip
}

func (l *laggingIndex) IndexedThrough(context.Context) (int64, error) {
	l.tipReads++
	return l.tick(), nil
}

// Tronscan counts the transaction rows it has indexed; the TRC-20 total is its ceiling sentinel.
func (l *laggingIndex) BlocksForAddress(_ context.Context, _ string, _ int64, offset, limit int) (DiscoveryPage, error) {
	page, indexed := l.visible(l.trx, offset, limit)
	page.Total = indexed
	return page, nil
}

func (l *laggingIndex) BlocksForToken(
	_ context.Context, _, _ string, _ int64, offset, limit int,
) (DiscoveryPage, error) {
	page, _ := l.visible(l.blocks, offset, limit)
	page.Total = tronscanCountCeiling
	return page, nil
}

func (l *laggingIndex) visible(blocks []int64, offset, limit int) (DiscoveryPage, int64) {
	l.pages++
	tip := l.tick()
	var visible []int64
	for _, block := range blocks {
		if block <= tip {
			visible = append(visible, block)
		}
	}
	rows := visible[min(offset, len(visible)):min(offset+limit, len(visible))]
	return DiscoveryPage{Blocks: append([]int64(nil), rows...), Rows: len(rows), Exhausted: len(rows) < limit},
		int64(len(visible))
}

var tokenWalkStart = json.RawMessage(`{"v":1,"phase":"trc20","asset":0,"offset":0}`)

func requireIndexBehindRefusal(t *testing.T, page historybackfill.Page, err error) {
	t.Helper()
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_tron_index_behind_boundary" || !safe.Retryable {
		t.Fatalf("got page %+v err %v, want a retryable history_tron_index_behind_boundary refusal", page, err)
	}
	if page.Done {
		t.Fatal("a walk completed against an index that had not reached the boundary")
	}
}

// The page is identical in all three cases; only Tronscan's tip decides whether it can end the walk.
func TestATokenWalkWaitsForTronscanToIndexTheBoundary(t *testing.T) {
	const boundary = 1000
	for _, tc := range []struct {
		name      string
		tip       int64
		completes bool
	}{
		{"tip one block below the boundary", boundary - 1, false},
		{"tip at the boundary", boundary, true},
		{"tip past the boundary", boundary + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			index := &laggingIndex{blocks: []int64{990, 800}, indexed: []int64{tc.tip}}
			blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
			adapter, blockchainID := newPagedTestAdapter(t, index, blocks, []string{usdtContract})

			page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, boundary, tokenWalkStart))
			if !tc.completes {
				requireIndexBehindRefusal(t, page, err)
				if index.pages != 0 || len(blocks.requested) != 0 {
					t.Fatalf("read %d page(s) and blocks %v from an index behind the boundary", index.pages, blocks.requested)
				}
				return
			}
			if err != nil || !page.Done {
				t.Fatalf("got page %+v err %v, want the short page to complete the walk", page, err)
			}
			if !slices.Equal(blocks.requested, []uint64{800, 990}) {
				t.Fatalf("read blocks %v, want 800 and 990", blocks.requested)
			}
		})
	}
}

// Newest-first paging: a page read before the tip reached H lacks rows Tronscan later adds above it.
func TestAPageReadBeforeTronscanReachedTheBoundaryNeverCompletesTheWalk(t *testing.T) {
	const boundary = 1000
	index := &laggingIndex{blocks: []int64{990, 800}, indexed: []int64{950, boundary}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
	adapter, blockchainID := newPagedTestAdapter(t, index, blocks, []string{usdtContract})
	ctx := context.Background()

	page, err := adapter.FetchPage(ctx, testJob(t, blockchainID, boundary, tokenWalkStart))
	requireIndexBehindRefusal(t, page, err)

	page, err = adapter.FetchPage(ctx, testJob(t, blockchainID, boundary, tokenWalkStart))
	if err != nil || !page.Done {
		t.Fatalf("retry once Tronscan reached the boundary: page %+v err %v, want completion", page, err)
	}
	if !slices.Contains(blocks.requested, 990) {
		t.Fatalf("the walk completed without block 990, which Tronscan indexed only after the "+
			"first read (blocks read: %v)", blocks.requested)
	}
}

// A reused seed's address has history below its floor, so a floored walk waits for Tronscan's tip like any other.
func TestAWalletWithAFloorWaitsForTronscansTip(t *testing.T) {
	const boundary = 1000
	index := &laggingIndex{blocks: []int64{990, 800}, indexed: []int64{1, 1, 1, boundary}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}
	adapter, blockchainID := newPagedTestAdapter(t, index, blocks, []string{usdtContract})
	ctx := context.Background()
	floor := int64(boundary)
	job := testJob(t, blockchainID, boundary, nil)
	job.HistoryFloorPosition = &floor

	refusals := 0
	for call := 0; call < 10; call++ {
		page, err := adapter.FetchPage(ctx, job)
		if err != nil {
			requireIndexBehindRefusal(t, page, err)
			refusals++
			continue
		}
		if page.Done {
			if refusals == 0 || !slices.Equal(blocks.requested, []uint64{800, 990}) {
				t.Fatalf("the walk completed after %d refusal(s) having read blocks %v, want it to wait for "+
					"Tronscan's tip and then read 800 and 990, which it indexed late", refusals, blocks.requested)
			}
			return
		}
		job.OpaqueCursor = page.OpaqueCursor
	}
	t.Fatalf("the walk never completed; blocks read %v", blocks.requested)
}

// The treasury has no floor: its walk waits, spending no attempt, while Tronscan is behind H, then imports what it missed.
func TestTheTreasuryWalkWaitsForTronscanToIndexItsBoundary(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	metaID, walletID := seedTronMainWallet(t, db, networkID)
	// H = 1000.
	seedTronLiveCheckpoint(t, db, networkID)
	if result := enrollTronMainWallet(t, db, networkID); result.Processed != 1 {
		t.Fatalf("enrollment = %+v, want the treasury enrolled", result)
	}

	deposit := transferAt(900, repeat("90", 32), repeat("e2", 32), otherAddress, treasuryAddress, "5000000")
	behind := int64(999)
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900}}, tip: &behind}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		900: blockEnvelope(deposit, time.Now().UTC().Add(-time.Hour)),
	}}
	loader, err := NewSQLAssetLoader(db)
	if err != nil {
		t.Fatalf("compose the asset loader: %v", err)
	}
	config := historybackfill.DefaultConfig()
	config.RetryBaseDelay, config.RetryMaximumDelay = time.Millisecond, time.Millisecond
	worker := newTronWorker(t, db, networkID, assetID, discovery, blocks, loader, config)
	ctx := context.Background()

	if handled, err := worker.RunOnce(ctx); !handled || err != nil {
		t.Fatalf("first attempt: (%v, %v), want a handled cycle that fails nothing while Tronscan catches up", handled, err)
	}
	var job struct {
		Status    string `gorm:"column:status"`
		Attempts  int    `gorm:"column:attempt_count"`
		LastError string `gorm:"column:last_error"`
	}
	if err := db.Raw(`SELECT status, attempt_count, last_error FROM history_backfill_jobs WHERE wallet_id = ?`,
		walletID).Scan(&job).Error; err != nil {
		t.Fatalf("read the treasury's history job: %v", err)
	}
	if job.Status != "pending" || job.Attempts != 0 || len(blocks.requested) != 0 ||
		!strings.Contains(job.LastError, "Tronscan at TRONSCAN_BASE_URL has indexed through block 999, below the block 1000") {
		t.Fatalf("job %+v after reading blocks %v, want a retry that spent no attempt, read nothing and names the setting",
			job, blocks.requested)
	}

	caughtUp := int64(1000)
	discovery.tip = &caughtUp
	status := func() string {
		t.Helper()
		var status string
		if err := db.Raw(`SELECT history_sync_status FROM wallet_meta WHERE id = ?`, metaID).
			Scan(&status).Error; err != nil {
			t.Fatalf("read wallet_meta: %v", err)
		}
		return status
	}
	for cycle := 0; cycle < 50 && status() != "completed"; cycle++ {
		claimed, err := worker.RunOnce(ctx)
		if err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
		if !claimed {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if got := status(); got != "completed" {
		t.Fatalf("treasury history is %q after Tronscan reached the boundary, want completed", got)
	}
	if effects := sumTreasuryEffects(t, db, networkID); effects.Sum != 5 {
		t.Fatalf("treasury effects sum to %v TRX, want the 5 TRX deposit in block 900", effects.Sum)
	}
}

// Allocation records a floor, yet a reused seed's address received money in the seconds Tronscan had not indexed.
func TestAFlooredDepositWalletImportsWhatTronscanIndexedLate(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	depositWalletID := seedTronWallet(t, db, networkID, assetID)
	seedTronLiveCheckpoint(t, db, networkID)
	enrollTronWallet(t, db, networkID, depositWalletID)
	var floor *int64
	if err := db.Raw(`SELECT history_floor_position FROM deposit_wallets WHERE id = ?`, depositWalletID).
		Scan(&floor).Error; err != nil || floor == nil || *floor != 1000 {
		t.Fatalf("history floor = %v (err %v), want 1000; without it this test proves nothing", floor, err)
	}

	// A prior life's 5 TRX at block 990, below H = 1000, which Tronscan indexes only on its fourth answer.
	index := &laggingIndex{trx: []int64{990}, indexed: []int64{989, 989, 989, 1000}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		990: blockEnvelope(transferAt(990, repeat("99", 32), repeat("e9", 32), otherAddress, walletAddress, "5000000"),
			time.Now().UTC().Add(-time.Hour)),
	}}
	loader, err := NewSQLAssetLoader(db)
	if err != nil {
		t.Fatalf("compose the asset loader: %v", err)
	}
	config := historybackfill.DefaultConfig()
	config.RetryBaseDelay, config.RetryMaximumDelay = time.Millisecond, time.Millisecond
	worker := newTronWorker(t, db, networkID, assetID, index, blocks, loader, config)
	var deposit models.DepositWallet
	for cycle := 0; cycle < 50; cycle++ {
		if _, err := worker.RunOnce(context.Background()); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
		if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
			t.Fatalf("read the deposit wallet: %v", err)
		}
		if deposit.HistorySyncStatus == models.DepositHistorySyncStatusCompleted {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	var attempts int
	if err := db.Raw(`SELECT attempt_count FROM history_backfill_jobs WHERE deposit_wallet_id = ?`,
		depositWalletID).Scan(&attempts).Error; err != nil {
		t.Fatalf("read the job: %v", err)
	}
	if credited := countTronCanonicalRows(t, db, networkID).credited; deposit.HistorySyncStatus !=
		models.DepositHistorySyncStatusCompleted || credited != 5 || attempts != 0 {
		t.Fatalf("history %q, credit %v TRX, %d attempt(s) spent: want completed with the 5 TRX at block 990, "+
			"waiting for Tronscan's tip without spending an attempt", deposit.HistorySyncStatus, credited, attempts)
	}
}
