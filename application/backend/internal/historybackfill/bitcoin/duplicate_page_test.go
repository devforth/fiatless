package bitcoin

import (
	"context"
	"testing"

	chainbitcoin "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Esplora resumes below a ROW, so a block holding two of the wallet's transactions straddles a page
// edge and is read twice. The values differ so a dropped coin cannot hide behind an equal sum.
func TestADuplicatePageDeliversTheSameRowsOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links first: an effect written before them is dropped.
	enrollDepositWallet(t, db, networkID, depositWalletID)

	const (
		blockPosition = 900
		firstSeed     = 1
		secondSeed    = 3
		firstSat      = 700_000
		secondSat     = 300_000
	)

	// Index 2: the coinbase is 0 and no two transactions share a position.
	secondDeposit := deposit(blockPosition, secondSeed, secondSat)
	secondDeposit.TransactionIndex = 2
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		blockPosition: blockWith(
			blockPosition, deposit(blockPosition, firstSeed, firstSat), secondDeposit),
	}}

	// The page edge falls between the two rows; claimed counts both, so completeness is not what ends this.
	discovery := &stubDiscovery{
		claimed: 2, tip: 2000,
		pages: []DiscoveryPage{
			{Transactions: []DiscoveredTransaction{
				{TxID: testHash(firstSeed), Height: blockPosition, Confirmed: true},
			}},
			{Transactions: []DiscoveredTransaction{
				{TxID: testHash(secondSeed), Height: blockPosition, Confirmed: true},
			}, Exhausted: true},
		},
	}

	worker := newHistoryWorker(t, db, networkID, discovery, blocks)
	for delivery := 0; delivery < 8; delivery++ {
		processed, err := worker.RunOnce(ctx)
		if err != nil {
			t.Fatalf("history delivery %d: %v", delivery, err)
		}
		if !processed {
			break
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
			"duplicate was never delivered, so one coin per outpoint below is what a "+
			"single delivery produces and says nothing about deduplication",
			blockPosition, delivered, blocks.requested)
	}

	confirmBitcoinTransactions(t, db, networkID)
	drainBitcoinCoinIngester(t, db, networkID)

	assertBitcoinCoin(t, db, networkID, testHash(firstSeed), 0, coinState{
		rows: 1, amountSat: firstSat, status: "available",
	})
	assertBitcoinCoin(t, db, networkID, testHash(secondSeed), 0, coinState{
		rows: 1, amountSat: secondSat, status: "available",
	})

	counts := countBitcoinCanonicalRows(t, db, networkID)
	if counts.transactions != 2 || counts.credited != 0.01 {
		t.Fatalf("a duplicated page produced %+v, want two transactions and exactly "+
			"0.01 BTC credited for 700,000 + 300,000 sat; a second effect for one "+
			"movement doubles the wallet's balance and both rows are individually "+
			"well formed", counts)
	}

	var wallet models.DepositWallet
	if err := db.First(&wallet, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if wallet.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("history_sync_status = %q, want completed: the walk must end where it "+
			"would have anyway, and a duplicate page must not strand the wallet — every "+
			"consolidation query requires 'completed', and on Bitcoin an unswept wallet "+
			"is an unpayable one", wallet.HistorySyncStatus)
	}
}
