package solana

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// History owns H inclusive, live H+1 on; weakened to <, the cutover slot is imported by nobody.
// The two deposits differ in value so an off-by-one in either direction changes the total.
func TestTheCutoverSlotItselfIsImported(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedSolanaNetwork(t, db)
	depositWalletID := seedDepositWallet(t, db, networkID, assetID)
	// NextPosition 1001, so the frozen boundary is H = 1000.
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links first: an effect written before them is dropped.
	enrollSolanaWallet(t, db, networkID, depositWalletID)

	const cutoverSlot, liveSlot = 1000, 1001
	eventTime := time.Now().UTC().Add(-time.Hour)

	// H keeps blockhash(0x11), the hash seedLiveCheckpoint froze for the boundary.
	atBoundary := transferObservation(cutoverSlot, otherAddress, walletAddress, 0x55)
	aboveBoundary := transferObservation(liveSlot, otherAddress, walletAddress, 0x56)
	aboveBoundary.BlockHash = blockhash(0x12)
	aboveBoundary.PreBalances = []uint64{5_000_000_000, 0}
	aboveBoundary.PostBalances = []uint64{999_995_000, 4_000_000_000}

	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{
		walletAddress: {{Slots: []int64{liveSlot, cutoverSlot}, Exhausted: true}},
	}}
	blocks := &stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chainsolana.Observation]{
		cutoverSlot: {
			Position: cutoverSlot, Hash: atBoundary.BlockHash, BlockTime: eventTime,
			Observations: []chainsolana.Observation{atBoundary},
		},
		liveSlot: {
			Position: liveSlot, Hash: aboveBoundary.BlockHash, BlockTime: eventTime,
			Observations: []chainsolana.Observation{aboveBoundary},
		},
	}}

	worker := newConvergenceWorker(t, db, networkID, assetID, discovery, blocks)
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

	counts := countCanonicalRows(t, db, networkID)
	if counts.credited != 1.5 {
		t.Fatalf("the wallet is credited %v SOL after history, want exactly 1.5 (the "+
			"deposit in the cutover slot %d, and NOT the 4 SOL deposit in %d which the "+
			"live scanner owns): 0 means the deposit in the boundary slot is credited "+
			"by nobody, 4 means the boundary is off by one the other way, 5.5 means "+
			"history walked into live's range. Rows: %+v",
			counts.credited, cutoverSlot, liveSlot, counts)
	}
	if counts.transactions != 1 {
		t.Fatalf("canonical rows = %+v, want exactly one transaction", counts)
	}

	// The clamp holds before the node is asked: H+1 must not even be fetched.
	var readCutover bool
	for _, position := range blocks.requested {
		if position == liveSlot {
			t.Fatalf("history read slot %d (requested %v); live scanning owns "+
				"everything from H+1", liveSlot, blocks.requested)
		}
		if position == cutoverSlot {
			readCutover = true
		}
	}
	if !readCutover {
		t.Fatalf("history never read the cutover slot %d (requested %v)",
			cutoverSlot, blocks.requested)
	}
}

func enrollSolanaWallet(
	t *testing.T, db *gorm.DB, networkID, depositWalletID uuid.UUID,
) {
	t.Helper()
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(
		EnrollmentPlan(networkID, time.Minute, 5))
	if err != nil {
		t.Fatalf("compose the activation plan: %v", err)
	}
	testutil.SetCreationFloor(t, db, depositWalletID)
	if enrolled, err := enqueuer.EnqueueExistingWallets(context.Background(), db, []uuid.UUID{networkID}, 1); err != nil || enrolled.Processed != 1 {
		t.Fatalf("enroll the deposit wallet's history: %+v, %v", enrolled, err)
	}
}
