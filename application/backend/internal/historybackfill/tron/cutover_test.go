package tron

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// History owns H inclusive, live H+1 on; weakened to <, the cutover block is imported by nobody.
// The two deposits differ in value so an off-by-one in either direction changes the total.
func TestTheCutoverBlockItselfIsImported(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedTronNetwork(t, db)
	depositWalletID := seedTronWallet(t, db, networkID, assetID)
	// NextPosition 1001, so the frozen boundary is H = 1000.
	seedTronLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links first: an effect written before them is dropped.
	enrollTronWallet(t, db, networkID, depositWalletID)

	const cutoverBlock, liveBlock = 1000, 1001
	eventTime := time.Now().UTC().Add(-time.Hour)

	// H's hash is the one seedTronLiveCheckpoint froze for the boundary.
	atBoundary := transferAt(cutoverBlock, repeat("ab", 32),
		repeat("cd", 32), otherAddress, walletAddress, "5000000")
	aboveBoundary := transferAt(liveBlock, repeat("cc", 32),
		repeat("ce", 32), otherAddress, walletAddress, "9000000")

	// Rows is 2 either way, so the coverage check passes and only the clamp keeps H+1 out.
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

	// The clamp holds before the node is asked: H+1 must not even be fetched.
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
