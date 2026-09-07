package solana

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/scan"
	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"
)

// TestTheCutoverSlotItselfIsImported closes R1's H/H+1 cutover cell for Solana.
//
// Enrollment freezes the upper boundary at `checkpoint.NextPosition - 1`
// (activation.go enqueueHistory) — H, the last slot the live scanner has
// COMMITTED. History owns everything up to and including H; live owns H+1
// onward. The seam is one comparison, in adapter.go fetchPage:
//
//	if slot >= 0 && slot <= boundary.Position
//
// Weakened to `<`, slot H is imported by NOBODY: history stops below it and the
// live scanner has already passed it. The deposit that landed in the cutover slot
// is silently and permanently uncredited, the job still completes, and
// history_sync_status still becomes 'completed' — which every consolidation query
// trusts.
//
// No fixture in this package placed a slot AT the boundary before this one.
// TestSlotsAboveTheBoundaryAreNeverRead offers 1200 and 900 against a boundary of
// 1000, and the rest use 800/900/2000/2100 — so `<=` compared equal to `<` on all
// of them, and the off-by-one that loses a deposit was invisible.
//
// The two deposits carry DIFFERENT amounts on purpose. With equal amounts,
// importing the wrong slot of the adjacent pair totals the same as importing the
// right one, and the assertion could not tell a working boundary from one shifted
// by exactly one slot.
func TestTheCutoverSlotItselfIsImported(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	networkID, assetID := seedSolanaNetwork(t, db)
	depositWalletID := seedQueuedDepositWallet(t, db, networkID, assetID)
	// NextPosition 1001, so the frozen boundary is H = 1000.
	seedLiveCheckpoint(t, db, networkID)
	ctx := context.Background()

	// Ownership links first: an effect written before them is dropped, and the
	// credit assertion below would then read zero for the wrong reason.
	activateSolanaWallet(t, db, networkID, depositWalletID)

	const cutoverSlot, liveSlot = 1000, 1001
	eventTime := time.Now().UTC().Add(-time.Hour)

	// H keeps transferObservation's blockhash(0x11), which is exactly what
	// seedLiveCheckpoint froze as the boundary's block_hash. Choosing another
	// would leave the checkpoint claiming slot 1000 hashes to one value while the
	// block row history writes for that same slot carries another — a pair of rows
	// no writer in this system can produce.
	atBoundary := transferObservation(cutoverSlot, otherAddress, walletAddress, 0x55)
	// H+1 is the live scanner's next commit. 4 SOL, so every wrong outcome has a
	// distinct total: 0 for neither, 1.5 for H only, 4 for H+1 only, 5.5 for both.
	aboveBoundary := transferObservation(liveSlot, otherAddress, walletAddress, 0x56)
	aboveBoundary.BlockHash = blockhash(0x12)
	aboveBoundary.PreBalances = []uint64{5_000_000_000, 0}
	aboveBoundary.PostBalances = []uint64{999_995_000, 4_000_000_000}

	// One page offering both, newest first, as getSignaturesForAddress answers.
	// The `until` bound is a request rather than a guarantee, which is what
	// adapter.go's clamp is defence in depth against.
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

	// The slot above the boundary was not even FETCHED, which is the stronger
	// property: the clamp holds before the node is asked, so a live lane that has
	// not yet committed H+1 is never raced for it.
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

// activateSolanaWallet runs the real allocation path, which is what creates the
// ownership link an effect is credited through and what enqueues the history job
// at a frozen boundary. The convergence test inlines this same sequence.
func activateSolanaWallet(
	t *testing.T, db *gorm.DB, networkID, depositWalletID uuid.UUID,
) {
	t.Helper()
	enqueuer, err := historybackfill.NewActivationEnqueuer(
		ActivationPlan(networkID, time.Minute, 5, false))
	if err != nil {
		t.Fatalf("compose the activation plan: %v", err)
	}
	allocations, err := walletallocation.NewSQLStore(db, enqueuer)
	if err != nil {
		t.Fatalf("compose the allocation store: %v", err)
	}
	job, err := allocations.Claim(
		context.Background(), "solana-cutover-test", []uuid.UUID{networkID}, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim the queued deposit wallet: %v (job %v)", err, job)
	}
	if err := allocations.Complete(context.Background(), *job, walletallocation.Allocation{
		WalletID: depositWalletID, Address: walletAddress, ActualAddressType: "solana_base58",
	}); err != nil {
		t.Fatalf("activate the deposit wallet: %v", err)
	}
}
