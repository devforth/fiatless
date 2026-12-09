package xrpl

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// History owns H inclusive, live H+1 on; weakened to <, the cutover ledger is imported by nobody.
// The two payments differ in value so an off-by-one in either direction changes the total.
func TestTheCutoverLedgerItselfIsImported(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedXRPLNetwork(t, db)
	depositWalletID := seedDepositWallet(t, db, networkID, assetID)
	// NextPosition 1001, so the frozen boundary is H = 1000.
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links first: an effect written before them is dropped.
	enrollXRPLWallet(t, db, networkID, depositWalletID)

	const cutoverLedger, liveLedger = 1000, 1001
	closeTime := time.Now().UTC().Add(-time.Hour)

	// H keeps payment()'s testHash(9), the hash seedLiveCheckpoint froze for the boundary.
	atBoundary := payment(cutoverLedger, otherAddress, walletAddress, 0x50)

	aboveBoundary := payment(liveLedger, otherAddress, walletAddress, 0x51)
	aboveBoundary.LedgerHash = testHash(0x51)
	aboveBoundary.AffectedNodes[1] = accountRoot(walletAddress, "21000000", "26000000")

	// The stub still reports [floor, boundary] searched, so only the clamp keeps H+1 out.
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

	// The clamp holds before the node is asked: H+1 must not even be fetched.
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
