package bitcoin

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// History owns H inclusive, live H+1 on; weakened to <, the cutover block is imported by nobody.
// The two deposits differ in value so an off-by-one in either direction changes the total.
func TestTheCutoverHeightItselfIsImported(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedDepositWallet(t, db, networkID, assetID)

	const cutoverHeight, liveHeight uint64 = 1000, 1001
	// The imported block IS the boundary, so the checkpoint must carry blockWith's hash for it;
	// blockWith seeds that hash with the height truncated to a byte, hence % 256.
	boundaryHash := testHash(byte(cutoverHeight % 256))
	seedCutoverCheckpoint(t, db, networkID, int64(cutoverHeight), boundaryHash)

	// Ownership links first: an effect written before them is dropped.
	enrollDepositWallet(t, db, networkID, depositWalletID)

	atBoundary := deposit(cutoverHeight, 1, 700_000)
	aboveBoundary := deposit(liveHeight, 2, 300_000)

	// Esplora's walk has no height bound, so the clamp alone keeps history out of live's range.
	// claimed is 2 because Enumerated counts a row before the clamp drops it.
	discovery := &stubDiscovery{
		claimed: 2, tip: 2000,
		indexHash: boundaryHash, indexHashSet: true,
		pages: []DiscoveryPage{{
			Transactions: []DiscoveredTransaction{
				{TxID: testHash(2), Height: int64(liveHeight), Confirmed: true},
				{TxID: testHash(1), Height: int64(cutoverHeight), Confirmed: true},
			},
			Exhausted: true,
		}},
	}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		cutoverHeight: blockWith(cutoverHeight, atBoundary),
		liveHeight:    blockWith(liveHeight, aboveBoundary),
	}}
	advanceUTXOCursor(t, db, networkID, int64(liveHeight))

	worker := newHistoryWorker(t, db, networkID, discovery, blocks)
	ctx := context.Background()
	for delivery := 0; delivery < 6; delivery++ {
		processed, err := worker.RunOnce(ctx)
		if err != nil {
			t.Fatalf("history delivery %d: %v", delivery, err)
		}
		if !processed {
			break
		}
	}

	var wallet models.DepositWallet
	if err := db.First(&wallet, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if wallet.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("history_sync_status = %q, want completed; the walk did not finish, "+
			"so it never reached the boundary and nothing below is evidence about it",
			wallet.HistorySyncStatus)
	}

	counts := countBitcoinCanonicalRows(t, db, networkID)
	if counts.credited != 0.007 {
		t.Fatalf("the wallet is credited %v BTC after history, want exactly 0.007 "+
			"(the 700,000 sat deposit in the cutover block %d, and NOT the 300,000 sat "+
			"deposit in %d which the live scanner owns): 0 means the deposit in the "+
			"boundary block is credited by nobody and its outpoint never exists, "+
			"0.003 means the boundary is off by one the other way, 0.01 means history "+
			"walked into live's range. Rows: %+v",
			counts.credited, cutoverHeight, liveHeight, counts)
	}
	if counts.transactions != 1 || counts.effects == 0 {
		t.Fatalf("canonical rows = %+v, want exactly one transaction with effects", counts)
	}

	// The clamp holds before the node is asked: H+1 must not even be fetched.
	var readCutover bool
	for _, position := range blocks.requested {
		if position == liveHeight {
			t.Fatalf("history read block %d (requested %v); live scanning owns "+
				"everything from H+1", liveHeight, blocks.requested)
		}
		if position == cutoverHeight {
			readCutover = true
		}
	}
	if !readCutover {
		t.Fatalf("history never read the cutover block %d (requested %v)",
			cutoverHeight, blocks.requested)
	}
}

func seedCutoverCheckpoint(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, position int64, bareHash string,
) {
	t.Helper()
	now := time.Now().UTC()
	hash := bareHash
	lag := int64(0)
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: networkID, Stream: chainbitcoin.Stream,
		NextPosition: position + 1, LastBlockHash: &hash, AllowlistRevision: 1,
		Version: 1, ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag,
	}).Error; err != nil {
		t.Fatalf("seed live checkpoint: %v", err)
	}
}
