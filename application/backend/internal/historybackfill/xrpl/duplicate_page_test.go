package xrpl

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"fiatless/internal/chainsync/scan"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// TestADuplicatePageDeliversTheSameRowsOnce closes R1's duplicate-page cell for
// XRPL. Solana has had this since the lane was written; XRPL and Tron did not.
//
// A lease can expire mid-delivery — the worker's own attempt accounting is built
// around that — and the page is then re-fetched and re-committed by whichever
// replica claims next. rippled also has no obligation to return disjoint pages:
// a marker names a resume point, not a guarantee that the ledger it resumes from
// has been fully consumed, so the same ledger legitimately appears on two
// consecutive pages of one walk.
//
// Either way the second commit presents a Payment the first already wrote. It
// must be RECOGNISED rather than re-created. A second effect for one Payment
// doubles the account's credited balance, and both rows are individually well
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
	networkID, assetID := seedXRPLNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links must exist BEFORE any effect is written, or the credit is
	// dropped and this test would read one credit having written none.
	activateXRPLWallet(t, db, networkID, depositWalletID)

	const ledgerIndex = 900
	observation := payment(ledgerIndex, otherAddress, walletAddress, 0x60)
	// A hash of its own: ledger 900 is not the boundary, and leaving it at
	// payment()'s testHash(9) would give two different ledgers one hash.
	observation.LedgerHash = testHash(0x60)
	closeTime := time.Now().UTC().Add(-time.Hour)

	// The SAME ledger on two consecutive pages. The first carries a marker so the
	// walk continues; the second omits one, which is how rippled signals the last
	// page of a range. This is what a redelivered page looks like from the store's
	// side, and it is also a shape a healthy node may legitimately produce.
	discovery := &stubDiscovery{pages: []DiscoveryPage{
		{Ledgers: []int64{ledgerIndex}, Marker: json.RawMessage(`{"ledger":900,"seq":1}`)},
		{Ledgers: []int64{ledgerIndex}},
	}}
	ledgers := &stubLedgers{ledgers: map[uint64]scan.BlockEnvelope[chainxrpl.Observation]{
		ledgerIndex: {
			Position: ledgerIndex, Hash: observation.LedgerHash, BlockTime: closeTime,
			Observations: []chainxrpl.Observation{observation},
		},
	}}

	worker := newXRPLConvergenceWorker(t, db, networkID, assetID, discovery, ledgers)
	for cycle := 0; cycle < 5; cycle++ {
		if _, err := worker.RunOnce(ctx); err != nil {
			t.Fatalf("history cycle %d: %v", cycle, err)
		}
	}

	// The ledger really was presented TWICE. Without this the test would pass on a
	// walk that discovered the second page and never read it, which proves nothing
	// about recognising a duplicate: unchanged counts and never-delivered look
	// identical from the row counts alone.
	delivered := 0
	for _, position := range ledgers.requested {
		if position == ledgerIndex {
			delivered++
		}
	}
	if delivered < 2 {
		t.Fatalf("ledger %d was read %d times (requested %v), want at least 2; the "+
			"duplicate was never delivered, so one credit below is what a single "+
			"delivery produces and says nothing about deduplication",
			ledgerIndex, delivered, ledgers.requested)
	}

	counts := countXRPLCanonicalRows(t, db, networkID)
	if counts.transactions != 1 || counts.credited != 1.0 {
		t.Fatalf("a duplicated page produced %+v, want one transaction and exactly "+
			"1 XRP credited; a second effect for one Payment doubles the account's "+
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
