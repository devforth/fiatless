package tron

import (
	"context"
	"testing"
	"time"

	"fiatless/internal/chainsync/scan"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// TestTheCutoverBlockItselfIsImported closes R1's H/H+1 cutover cell for Tron.
//
// Enrollment freezes the upper boundary at `checkpoint.NextPosition - 1`
// (activation.go enqueueHistory) — H, the last block the live scanner has
// COMMITTED. History owns everything up to and including H; live owns H+1
// onward. The seam is one comparison, adapter.go:272:
//
//	if position >= 0 && position <= boundary.Position
//
// Weakened to `<`, block H is imported by NOBODY: history stops below it and the
// live scanner has already passed it. The deposit that landed in the cutover
// block is silently and permanently uncredited, the job still completes, and
// history_sync_status still becomes 'completed' — which every consolidation query
// trusts. Dropped entirely, history reads into the range live scanning is still
// responsible for reconciling through reorgs.
//
// No fixture in this package placed a block AT the boundary before this one.
// TestBlocksAboveTheBoundaryAreNeverRead offers 900 and 1200 against a boundary
// of 1000, and every other fixture uses 900/901/902 — so `<=` compared equal to
// `<` on all of them, and the off-by-one that loses a deposit was invisible.
//
// The two deposits carry DIFFERENT amounts on purpose. With equal amounts,
// importing the wrong block of the adjacent pair totals the same as importing
// the right one, and the assertion could not tell a working boundary from one
// shifted by exactly one block.
func TestTheCutoverBlockItselfIsImported(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	depositWalletID := seedQueuedTronWallet(t, db, networkID, assetID)
	// NextPosition 1001, so the frozen boundary is H = 1000.
	seedTronLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links first: an effect written before them is dropped, and the
	// credit assertion below would then read zero for the wrong reason.
	activateTronWallet(t, db, networkID, depositWalletID)

	const cutoverBlock, liveBlock = 1000, 1001
	eventTime := time.Now().UTC().Add(-time.Hour)

	// H's block hash is the one seedTronLiveCheckpoint froze as the boundary's
	// block_hash. Choosing another would leave the checkpoint claiming block 1000
	// hashes to one value while the block row history writes for that same block
	// carries another — a pair of rows no writer in this system can produce.
	atBoundary := transferAt(cutoverBlock, "0x"+repeat("ab", 32),
		"0x"+repeat("cd", 32), otherAddress, walletAddress, "5000000")
	// H+1 is the live scanner's next commit. 9 TRX, so every wrong outcome has a
	// distinct total: 0 for neither, 5 for H only, 9 for H+1 only, 14 for both.
	aboveBoundary := transferAt(liveBlock, "0x"+repeat("cc", 32),
		"0x"+repeat("ce", 32), otherAddress, walletAddress, "9000000")

	// One page offering both. Tronscan filtering by block range is a request, not
	// a guarantee, which is what adapter.go:266's comment means by the boundary
	// being applied HERE and only here. Rows is 2 either way, so the walk's own
	// coverage check against Tronscan's reported total still passes and the clamp
	// is what has to hold.
	discovery := &stubDiscovery{trx: map[int][]int64{0: {cutoverBlock, liveBlock}}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{
		cutoverBlock: {
			Position: cutoverBlock, Hash: atBoundary.BlockHash, BlockTime: eventTime,
			Observations: []chaintron.Observation{atBoundary},
		},
		liveBlock: {
			Position: liveBlock, Hash: aboveBoundary.BlockHash, BlockTime: eventTime,
			Observations: []chaintron.Observation{aboveBoundary},
		},
	}}

	worker := newTronConvergenceWorker(t, db, networkID, assetID, discovery, blocks)
	for cycle := 0; cycle < 6; cycle++ {
		if _, err := worker.RunOnce(ctx); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}

	var deposit models.DepositWallet
	if err := db.First(&deposit, "id = ?", depositWalletID).Error; err != nil {
		t.Fatalf("read the deposit wallet: %v", err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusCompleted {
		t.Fatalf("history_sync_status = %q, want completed; the walk did not finish, "+
			"so it never reached the boundary and nothing below is evidence about it",
			deposit.HistorySyncStatus)
	}

	counts := countTronCanonicalRows(t, db, networkID)
	if counts.credited != 5.0 {
		t.Fatalf("the wallet is credited %v TRX after history, want exactly 5 (the "+
			"deposit in the cutover block %d, and NOT the 9 TRX deposit in %d which "+
			"the live scanner owns): 0 means the deposit in the boundary block is "+
			"credited by nobody, 9 means the boundary is off by one the other way, "+
			"14 means history walked into live's range. Rows: %+v",
			counts.credited, cutoverBlock, liveBlock, counts)
	}
	if counts.transactions != 1 || counts.effects == 0 {
		t.Fatalf("canonical rows = %+v, want exactly one transaction with effects", counts)
	}

	// The block above the boundary was not even FETCHED, which is the stronger
	// property: the clamp holds before the node is asked, so a live lane that has
	// not yet committed H+1 is never raced for it.
	var readCutover bool
	for _, position := range blocks.requested {
		if position == liveBlock {
			t.Fatalf("history read block %d (requested %v); live scanning owns "+
				"everything from H+1", liveBlock, blocks.requested)
		}
		if position == cutoverBlock {
			readCutover = true
		}
	}
	if !readCutover {
		t.Fatalf("history never read the cutover block %d (requested %v)",
			cutoverBlock, blocks.requested)
	}
}

// transferAt is transferObservation with the block it landed in under the
// caller's control. The shared helper hardwires block 900, which cannot express
// a transaction at the boundary.
func transferAt(
	block uint64, blockHash, txHash, from, to, valueSun string,
) chaintron.Observation {
	recipient := to
	return chaintron.Observation{
		TxHash: txHash, BlockHash: blockHash, BlockNumber: block,
		ContractType: "TransferContract",
		From:         from, To: &recipient,
		ValueSun: valueSun, FeeSun: "1000", Succeeded: true,
	}
}
