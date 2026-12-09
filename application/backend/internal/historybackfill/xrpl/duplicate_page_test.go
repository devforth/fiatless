package xrpl

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A marker names a resume point, not a consumed ledger, so one ledger may appear on two pages.
// uq_chain_effects_event_key refuses a second effect, so the risk is a stuck wallet, not a doubled one.
func TestADuplicatePageDeliversTheSameRowsOnce(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedXRPLNetwork(t, db)
	depositWalletID := seedDepositWallet(t, db, networkID, assetID)
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links first: an effect written before them is dropped.
	enrollXRPLWallet(t, db, networkID, depositWalletID)

	const ledgerIndex = 900
	observation := payment(ledgerIndex, otherAddress, walletAddress, 0x60)
	// Its own hash: payment()'s testHash(9) is the boundary ledger's.
	observation.LedgerHash = testHash(0x60)
	closeTime := time.Now().UTC().Add(-time.Hour)

	// The same ledger on two consecutive pages; the second has no marker, rippled's last-page signal.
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

	// Prove the ledger was read twice: unchanged counts and never-delivered look identical.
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
