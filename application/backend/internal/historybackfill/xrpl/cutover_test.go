package xrpl

import (
	"context"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/scan"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// TestTheCutoverLedgerItselfIsImported closes R1's H/H+1 cutover cell.
//
// Enrollment freezes the upper boundary at `checkpoint.NextPosition - 1`
// (activation.go enqueueHistory) — H, the last ledger the live scanner has
// COMMITTED. History therefore owns everything up to and including H, and live
// scanning owns H+1 onward. The seam is one comparison, adapter.go:285:
//
//	if ledger > 0 && ledger <= boundary.Position
//
// Both directions of that `<=` move money, and they fail in opposite ways:
//
//   - Weakened to `<`, ledger H is imported by NOBODY. History stops below it
//     and the live scanner has already passed it, so a deposit that landed in
//     the cutover ledger is silently and permanently uncredited. Nothing
//     retries: the job completes, history_sync_status becomes 'completed', and
//     every consolidation query trusts that flag.
//   - Dropped entirely, history reaches into the range live scanning still owns.
//
// The existing fixtures could not see the first case. TestLedgersAboveTheBoundaryAreNeverRead
// offers 900 and 1200 against a boundary of 1000, and every other adapter test
// uses 900 — so no fixture in this package places a ledger AT the boundary, and
// `<=` compared equal to `<` on all of them. This test puts a real credited
// Payment in ledger 1000 exactly.
//
// The two payments credit DIFFERENT amounts on purpose. With equal amounts,
// importing the wrong ledger of the pair produces the same total as importing
// the right one, and the assertion could not tell a working boundary from one
// shifted by exactly one ledger.
func TestTheCutoverLedgerItselfIsImported(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedXRPLNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	// NextPosition 1001, so the frozen boundary is H = 1000.
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links first: an effect written before them is dropped, and this
	// test would then read zero credit for the right reason and the wrong one.
	activateXRPLWallet(t, db, networkID, depositWalletID)

	const cutoverLedger, liveLedger = 1000, 1001
	closeTime := time.Now().UTC().Add(-time.Hour)

	// H: history's last ledger. 1 XRP.
	//
	// Its ledger hash is left at payment()'s testHash(9), which is exactly what
	// seedLiveCheckpoint froze as the boundary's block_hash. Choosing a different
	// one would leave the checkpoint claiming ledger 1000 hashes to one value
	// while the block row history writes for that same ledger carries another —
	// a pair of rows no writer in this system can produce, and the fixture would
	// then be proving the boundary against a chain that does not exist.
	atBoundary := payment(cutoverLedger, otherAddress, walletAddress, 0x50)

	// H+1: the live scanner's next commit, which history must not reach. 5 XRP,
	// so every wrong outcome has its own total — 0 for neither, 1 for H only,
	// 5 for H+1 only, 6 for both.
	aboveBoundary := payment(liveLedger, otherAddress, walletAddress, 0x51)
	aboveBoundary.LedgerHash = testHash(0x51)
	aboveBoundary.AffectedNodes[1] = accountRoot(walletAddress, "21000000", "26000000")

	// One page offering both. A node that ignores ledger_index_max is exactly
	// what adapter.go fetchPage's "defence in depth" comment describes, and the
	// stub still reports having searched [floor, boundary], so the completeness
	// check passes and the clamp is what has to hold.
	discovery := &stubDiscovery{pages: []DiscoveryPage{
		{Ledgers: []int64{cutoverLedger, liveLedger}},
	}}
	ledgers := &stubLedgers{ledgers: map[uint64]scan.BlockEnvelope[chainxrpl.Observation]{
		cutoverLedger: {
			Position: cutoverLedger, Hash: "0x" + strings.ToLower(atBoundary.LedgerHash),
			BlockTime: closeTime, Observations: []chainxrpl.Observation{atBoundary},
		},
		liveLedger: {
			Position: liveLedger, Hash: "0x" + strings.ToLower(aboveBoundary.LedgerHash),
			BlockTime: closeTime, Observations: []chainxrpl.Observation{aboveBoundary},
		},
	}}

	worker := newXRPLConvergenceWorker(t, db, networkID, assetID, discovery, ledgers)
	for cycle := 0; cycle < 4; cycle++ {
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

	counts := countXRPLCanonicalRows(t, db, networkID)
	if counts.credited != 1.0 {
		t.Fatalf("the wallet is credited %v XRP after history, want exactly 1 (the "+
			"1 XRP Payment in the cutover ledger %d, and NOT the 5 XRP Payment in %d "+
			"which the live scanner owns): 0 means the deposit in the boundary ledger "+
			"is credited by nobody, 5 means the boundary is off by one in the other "+
			"direction, 6 means history walked into live's range. Rows: %+v",
			counts.credited, cutoverLedger, liveLedger, counts)
	}
	if counts.transactions != 1 || counts.effects == 0 {
		t.Fatalf("canonical rows = %+v, want exactly one transaction with effects", counts)
	}

	// The ledger above the boundary was not even FETCHED, which is the stronger
	// property: the clamp holds before the node is asked, so a live lane that has
	// not yet committed H+1 is never raced.
	for _, position := range ledgers.requested {
		if position == liveLedger {
			t.Fatalf("history read ledger %d (requested %v); live scanning owns it "+
				"from H+1 and the frozen boundary is the only ceiling this adapter may "+
				"query", liveLedger, ledgers.requested)
		}
	}
	var readCutover bool
	for _, position := range ledgers.requested {
		if position == cutoverLedger {
			readCutover = true
		}
	}
	if !readCutover {
		t.Fatalf("history never read the cutover ledger %d (requested %v)",
			cutoverLedger, ledgers.requested)
	}
}
