package bitcoin

import (
	"context"
	"testing"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// TestADuplicatePageDeliversTheSameRowsOnce closes R1's duplicate-page cell for
// Bitcoin, the last of the four chains without one. Solana has had it inline
// since the lane was written; Tron and XRPL carry a file of this name.
//
// A lease can expire mid-delivery — the worker's own attempt accounting is built
// around that — and the page is then re-fetched and re-committed by whichever
// replica claims next. Esplora's pagination makes it ordinary even without a
// lost lease: /address/:addr/txs/chain resumes below a last_seen_txid, which is
// a ROW, so a wallet with two transactions in one block has that BLOCK named by
// rows on both sides of a page edge. The block is then read twice in one healthy
// walk, and importHeights imports every observation of it that touches the
// wallet on each read.
//
// Note which duplicate is reachable. A page that re-serves a txid the walk
// already counted is caught in the cursor by FloorTxIDs (adapter.go:394-423) and
// never reaches the node at all, so it exercises nothing downstream. The
// straddled block is the case that does: two DIFFERENT rows, both legitimately
// counted, both naming one height. That is the fixture below.
//
// Either way the second commit presents transfers the first already wrote. They
// must be RECOGNISED rather than re-created. A second effect for one movement
// doubles the wallet's credited balance, and on Bitcoin a second bitcoin_utxos
// row is a second spendable coin that does not exist — the withdrawal built over
// it is rejected by the network with the holds already taken.
//
// The two deposits carry DIFFERENT values, 700,000 and 300,000 sat, and that is
// deliberate. With one value the "one of each" and "two of one, none of the
// other" outcomes both sum to the same number and the assertion below would
// hold under a lane that dropped a real coin. The coins are also compared as
// whole rows rather than counted, because a count is honest while two rows split
// one output's value between them.
//
// NON-VACUITY, and what it revealed. Breaking the Go-side gate that skips effect
// writes for a recognised event (canonical/writer.go:895,
// `create.RowsAffected == 1` -> `>= 0`) fails this test — but NOT by doubling the
// credit. The SECOND delivery is REFUSED: `history_page_commit_failed`, raised on
// delivery 1, which is the duplicate. PostgreSQL holds the invariant through
// `uq_chain_effects_event_key UNIQUE (event_id, effect_key)`, so a second effect
// for one event cannot be inserted at all and the Go check is defence in depth
// over it rather than the thing enforcing it. Same result as on Tron, through a
// different lane.
//
// That also means the failure this test guards against is a STUCK wallet rather
// than an inflated balance: a duplicate page that cannot commit retries until the
// attempt budget is gone, the wallet never reaches 'completed', and every
// consolidation query requires 'completed'. Both halves are asserted below — one
// coin per outpoint AND a completed wallet.
func TestADuplicatePageDeliversTheSameRowsOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedBitcoinNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links must exist BEFORE any effect is written, or the credit is
	// dropped and this test would read one coin having materialised none.
	activateDepositWallet(t, db, networkID, depositWalletID)

	const (
		blockPosition = 900
		firstSeed     = 1
		secondSeed    = 3
		firstSat      = 700_000
		secondSat     = 300_000
	)

	// One block, two of the wallet's transactions in it. TransactionIndex is
	// bumped on the second so the block is a block a node could have produced:
	// the coinbase is 0 and no two transactions share a position.
	secondDeposit := deposit(blockPosition, secondSeed, secondSat)
	secondDeposit.TransactionIndex = 2
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainbitcoin.Observation]{
		blockPosition: blockWith(
			blockPosition, deposit(blockPosition, firstSeed, firstSat), secondDeposit),
	}}

	// The page edge falls BETWEEN the two rows. The first page is not short, so
	// the walk resumes below its oldest row and is handed the second row of the
	// same block; `claimed` sums both, so the index's own coverage claim still
	// matches what the walk enumerated and the completeness check is not what
	// ends this.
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

	// The block really was presented TWICE. Without this the test would pass on a
	// walk that stopped after the first page, which proves nothing about
	// recognising a duplicate: unchanged counts and never-delivered look identical
	// from the row counts alone. This is not hypothetical here — the two
	// re-delivery calls in convergence_test.go claimed no job at all until this
	// guard's absence was noticed.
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

	// The confirmation worker owns this transition for imported and live rows
	// alike; a coin enters the spendable set only from a CONFIRMED transaction.
	confirmBitcoinTransactions(t, db, networkID)
	drainBitcoinCoinIngester(t, db, networkID)

	assertBitcoinCoin(t, db, networkID, "0x"+testHash(firstSeed), 0, coinState{
		rows: 1, amountSat: firstSat, status: "available",
	})
	assertBitcoinCoin(t, db, networkID, "0x"+testHash(secondSeed), 0, coinState{
		rows: 1, amountSat: secondSat, status: "available",
	})

	// And the canonical rows the coins are derived from. The sum is asserted as
	// well as the transaction count, because two effects each carrying half the
	// value would keep a count honest and the balance wrong.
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
