package tron

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// A Tronscan index that moves one step per call, so what a page holds depends on when it was read.
type laggingIndex struct {
	blocks   []int64 // this wallet's token rows, newest first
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

func (l *laggingIndex) BlocksForAddress(context.Context, string, int, int) (DiscoveryPage, error) {
	return DiscoveryPage{Exhausted: true}, nil
}

func (l *laggingIndex) BlocksForToken(
	_ context.Context, _, _ string, offset, limit int,
) (DiscoveryPage, error) {
	l.pages++
	tip := l.tick()
	var visible []int64
	for _, block := range l.blocks {
		if block <= tip {
			visible = append(visible, block)
		}
	}
	rows := visible[min(offset, len(visible)):min(offset+limit, len(visible))]
	return DiscoveryPage{
		Blocks: append([]int64(nil), rows...), Rows: len(rows),
		Total: tronscanCountCeiling, Exhausted: len(rows) < limit,
	}, nil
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

// Nothing precedes a floor and live has scanned the wallet since, so a lagging tip must not hold it.
func TestAWalletWithAFloorDoesNotWaitForTronscansTip(t *testing.T) {
	const boundary = 1000
	index := &laggingIndex{blocks: []int64{990, 800}, indexed: []int64{1}}
	adapter, blockchainID := newPagedTestAdapter(t, index,
		&stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}, []string{usdtContract})
	ctx := context.Background()
	floor := int64(boundary)
	job := testJob(t, blockchainID, boundary, nil)
	job.HistoryFloorPosition = &floor

	page, err := adapter.FetchPage(ctx, job)
	if err != nil || page.Done {
		t.Fatalf("TRX phase: page %+v err %v", page, err)
	}
	job.OpaqueCursor = page.OpaqueCursor
	page, err = adapter.FetchPage(ctx, job)
	if err != nil || !page.Done {
		t.Fatalf("token phase: page %+v err %v, want a floored wallet to complete", page, err)
	}
	if index.tipReads != 0 {
		t.Fatalf("read Tronscan's tip %d time(s) for a wallet with a floor", index.tipReads)
	}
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

	if _, err := worker.RunOnce(ctx); err == nil ||
		!strings.Contains(err.Error(), "retry scheduled with code history_tron_index_behind_boundary") {
		t.Fatalf("first attempt: %v, want a retry scheduled for history_tron_index_behind_boundary", err)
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
	if job.Status != "retry" || job.Attempts != 0 || len(blocks.requested) != 0 ||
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

// Allocation records a floor, so a lagging tip does not hold a fresh deposit wallet's history.
func TestAFlooredDepositWalletDoesNotWaitForTronscansTip(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	depositWalletID := seedQueuedTronWallet(t, db, networkID, assetID)
	seedTronLiveCheckpoint(t, db, networkID)
	activateTronWallet(t, db, networkID, depositWalletID)
	var floor *int64
	if err := db.Raw(`SELECT history_floor_position FROM deposit_wallets WHERE id = ?`, depositWalletID).
		Scan(&floor).Error; err != nil || floor == nil || *floor != 1000 {
		t.Fatalf("history floor = %v (err %v), want 1000; without it this test proves nothing", floor, err)
	}

	behind := int64(1)
	discovery := &stubDiscovery{trx: map[int][]int64{}, tip: &behind}
	worker := newTronConvergenceWorker(t, db, networkID, assetID, discovery,
		&stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}})
	for cycle := 0; cycle < 4; cycle++ {
		if _, err := worker.RunOnce(context.Background()); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}
	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted || discovery.tipReads != 0 {
		t.Fatalf("history_sync_status = %q after %d tip read(s), want completed without reading the tip",
			deposit.HistorySyncStatus, discovery.tipReads)
	}
}
