package bitcoin

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	bitcoinlive "fiatless/internal/chainsync/bitcoin/live"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// TestTheCutoverHeightItselfIsImported closes R1's H/H+1 cutover cell for
// Bitcoin.
//
// Enrollment freezes the upper boundary at `checkpoint.NextPosition - 1`
// (activation.go enqueueHistory) — H, the last block the live scanner has
// COMMITTED. History owns everything up to and including H; live owns H+1
// onward. The seam is one comparison, adapter.go:425:
//
//	if transaction.Height <= boundary.Position
//
// Weakened to `<`, height H is imported by NOBODY: history stops below it and the
// live scanner has already passed it. The deposit that landed in the cutover block
// is silently and permanently uncredited — and on Bitcoin that also means its
// OUTPOINT is never created, so the coin is not merely missing from the balance,
// it is unspendable by the sweep that would consolidate it. The job still
// completes and history_sync_status still becomes 'completed', which every
// consolidation query trusts.
//
// No fixture in this package placed a transaction AT the boundary before this one:
// the heights in use are 0, 700, 800, 900, 950, 1400 and 1500 against a boundary
// of 1000, so `<=` compared equal to `<` on all of them.
//
// The two deposits carry DIFFERENT amounts on purpose. With equal amounts,
// importing the wrong height of the adjacent pair totals the same as importing the
// right one, and the assertion could not tell a working boundary from one shifted
// by exactly one block.
func TestTheCutoverHeightItselfIsImported(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)

	const cutoverHeight, liveHeight uint64 = 1000, 1001
	// The shared seedLiveCheckpoint freezes testHash(9) as the boundary's hash,
	// which is not the hash blockWith gives height 1000. Since this is the one
	// test whose imported block IS the boundary, the two have to agree: otherwise
	// the checkpoint claims height 1000 hashes to one value while the block row
	// history writes for that same height carries another, and the fixture would
	// be proving the boundary against a chain that does not exist.
	// % 256 spelled out because blockWith truncates the height to a byte for its
	// hash seed, and 1000 does not fit one.
	boundaryHash := testHash(byte(cutoverHeight % 256))
	seedCutoverCheckpoint(t, db, networkID, int64(cutoverHeight), boundaryHash)

	// Ownership links first: an effect written before them is dropped, and the
	// credit assertion below would then read zero for the wrong reason.
	activateDepositWallet(t, db, networkID, depositWalletID)

	// 700,000 sat at H; 300,000 at H+1. Every wrong outcome gets a distinct total:
	// 0 for neither, 0.007 for H only, 0.003 for H+1 only, 0.01 for both.
	atBoundary := deposit(cutoverHeight, 1, 700_000)
	aboveBoundary := deposit(liveHeight, 2, 300_000)

	// One page offering both. Esplora's address walk is not bounded by height at
	// all — it returns the address's confirmed transactions newest first — so the
	// clamp is the ONLY thing keeping history out of live's range, not defence in
	// depth against a misbehaving provider. `claimed` is 2 because Enumerated
	// counts a discovered row before the clamp sees it (adapter.go:424), so
	// dropping the above-boundary row must not look like a short walk.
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

	// The block above the boundary was not even FETCHED, which is the stronger
	// property: the clamp holds before the node is asked, so a live lane that has
	// not yet committed H+1 is never raced for it.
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

// seedCutoverCheckpoint is seedLiveCheckpoint with the boundary's block hash
// under the caller's control, so a test whose imported block IS the boundary can
// keep the checkpoint and the chain consistent with each other.
func seedCutoverCheckpoint(
	t *testing.T, db *gorm.DB, networkID uuid.UUID, position int64, bareHash string,
) {
	t.Helper()
	now := time.Now().UTC()
	hash := "0x" + bareHash
	lag := int64(0)
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: uuid.New(), BlockchainID: networkID, Stream: bitcoinlive.Stream,
		NextPosition: position + 1, LastBlockHash: &hash, AllowlistRevision: 1,
		Version: 1, ObservedPosition: &position, ObservedHash: &hash,
		NodeHeadsObservedAt: &now, LastSuccessfulScanAt: &now,
		ScannerStale: false, ScannerLag: &lag,
	}).Error; err != nil {
		t.Fatalf("seed live checkpoint: %v", err)
	}
}
