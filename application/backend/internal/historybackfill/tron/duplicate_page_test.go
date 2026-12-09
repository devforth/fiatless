package tron

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// start is a ROW offset, so a block holding several of the wallet's rows straddles a page edge and
// is read twice. uq_chain_effects_event_key refuses a second effect, so the risk is a stuck wallet.
func TestADuplicatePageDeliversTheSameRowsOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	depositWalletID := seedTronWallet(t, db, networkID, assetID)
	seedTronLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links first: an effect written before them is dropped.
	enrollTronWallet(t, db, networkID, depositWalletID)

	const blockPosition = 900
	blockHash := repeat("11", 32)
	observation := transferObservation(otherAddress, walletAddress, "5000000")
	eventTime := time.Now().UTC().Add(-time.Hour)

	// Page size 1 puts the two rows naming one block on either side of a page edge; the total matches both.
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

	// Prove the block was read twice: unchanged counts and never-delivered look identical.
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
		networkID, discovery, blocks, decoder, 1, loader, Config{PageSize: pageSize})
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
