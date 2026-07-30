package tron

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// TestADuplicatePageDeliversTheSameRowsOnce closes R1's duplicate-page cell for
// Tron. Solana has had this since the lane was written; Tron and XRPL did not.
//
// A lease can expire mid-delivery — the worker's own attempt accounting is built
// around that — and the page is then re-fetched and re-committed by whichever
// replica claims next. Tronscan pagination makes it ordinary even without a lost
// lease: `start` is a ROW offset, and a wallet with several transactions in one
// block has that block named by rows on both sides of a page edge, so the same
// block is imported twice in one healthy walk.
//
// Either way the second commit presents a transfer the first already wrote. It
// must be RECOGNISED rather than re-created. A second effect for one movement
// doubles the wallet's credited balance, and both rows are individually well
// formed, so nothing looks wrong from any query an operator would think to run.
//
// The amount is summed rather than only counted, because two effects each
// carrying half the value would keep a count honest and the balance wrong.
//
// NON-VACUITY, and what it revealed. Breaking the Go-side gate that skips effect
// writes for a recognised event (canonical/writer.go:895,
// `create.RowsAffected == 1` -> `>= 0`) fails this test — but NOT by doubling the
// credit. The page commit is REFUSED: `history_page_commit_failed`. PostgreSQL
// holds the invariant through `uq_chain_effects_event_key UNIQUE (event_id,
// effect_key)` (read from pg_catalog on a built database, not from migration
// text), so a second effect for one event cannot be inserted at all and the Go
// check is defence in depth over it rather than the thing enforcing it.
//
// That is the architecture this project requires, and it also means the failure
// this test guards against is a STUCK wallet rather than an inflated balance: a
// duplicate page that cannot commit retries until the attempt budget is gone, the
// wallet never reaches 'completed', and every consolidation query requires
// 'completed'. Both halves are asserted below — one credit AND a completed
// wallet.
func TestADuplicatePageDeliversTheSameRowsOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	depositWalletID := seedQueuedTronWallet(t, db, networkID, assetID)
	seedTronLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links must exist BEFORE any effect is written, or the credit is
	// dropped and this test would read one credit having written none.
	activateTronWallet(t, db, networkID, depositWalletID)

	const blockPosition = 900
	blockHash := "0x" + repeat("11", 32)
	observation := transferObservation(otherAddress, walletAddress, "5000000")
	eventTime := time.Now().UTC().Add(-time.Hour)

	// The SAME block named by two consecutive row offsets. With a page size of 1
	// each row is its own page, which is the smallest fixture that makes the row
	// offset cross a page edge on one block — exactly the redelivery shape.
	// reportedTotal sums both rows, so Tronscan's own coverage claim still matches
	// what the walk consumed and the completeness check is not what ends it.
	discovery := &stubDiscovery{trx: map[int][]int64{
		0: {blockPosition},
		1: {blockPosition},
	}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		blockPosition: {
			Position: blockPosition, Hash: blockHash, BlockTime: eventTime,
			Observations: []chaintron.Observation{observation},
		},
	}}

	worker := newTronPagedWorker(t, db, networkID, assetID, discovery, blocks, 1)
	for cycle := 0; cycle < 8; cycle++ {
		if _, err := worker.RunOnce(ctx); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}

	// The block really was presented TWICE. Without this the test would pass on a
	// walk that stopped after the first page, which proves nothing about
	// recognising a duplicate: unchanged counts and never-delivered look identical
	// from the row counts alone.
	delivered := 0
	for _, position := range blocks.requested {
		if position == blockPosition {
			delivered++
		}
	}
	if delivered < 2 {
		t.Fatalf("block %d was read %d times (requested %v), want at least 2; the "+
			"duplicate was never delivered, so one credit below is what a single "+
			"delivery produces and says nothing about deduplication",
			blockPosition, delivered, blocks.requested)
	}

	counts := countTronCanonicalRows(t, db, networkID)
	if counts.transactions != 1 || counts.credited != 5.0 {
		t.Fatalf("a duplicated page produced %+v, want one transaction and exactly "+
			"5 TRX credited; a second effect for one movement doubles the wallet's "+
			"balance and both rows are individually well formed", counts)
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("history_sync_status = %q, want completed: the walk must end where it "+
			"would have anyway, and a duplicate page must not strand the wallet",
			deposit.HistorySyncStatus)
	}
}

// newTronPagedWorker is newTronConvergenceWorker with the page size under the
// caller's control. The shared helper takes Config{}, which defaults to 50 rows,
// and a page edge cannot be crossed with fewer rows than that.
func newTronPagedWorker(
	t *testing.T, db *gorm.DB, networkID, assetID uuid.UUID,
	discovery Discovery, blocks BlockSource, pageSize int,
) *historybackfill.Worker {
	t.Helper()
	decoder, err := chaintron.NewDecoder(
		chaintron.Asset{ChainAssetID: assetID, Decimals: 6}, nil)
	if err != nil {
		t.Fatalf("compose a decoder: %v", err)
	}
	loader, err := NewSQLAssetLoader(db)
	if err != nil {
		t.Fatalf("compose the asset loader: %v", err)
	}
	adapter, err := NewAdapter(
		networkID, discovery, blocks, decoder, loader, Config{PageSize: pageSize})
	if err != nil {
		t.Fatalf("compose the adapter: %v", err)
	}
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		t.Fatalf("register the adapter: %v", err)
	}
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	pageWriter, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		t.Fatalf("compose the page writer: %v", err)
	}
	store, err := historybackfill.NewSQLStore(db, pageWriter)
	if err != nil {
		t.Fatalf("compose the history store: %v", err)
	}
	worker, err := historybackfill.NewWorker(store, registry, historybackfill.DefaultConfig())
	if err != nil {
		t.Fatalf("compose the history worker: %v", err)
	}
	return worker
}
