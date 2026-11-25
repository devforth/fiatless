package evmsweep

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// R28-SCALE-POLICY-RELEASE: a deposit to a wallet a long session already read joins a following session once the long
// one has drained for a quiet period, and goes ahead of the drain's backlog, instead of waiting hours for it to end.
// The following session leaves the drain's own wallets to it; a younger drain opens none.
func TestAWalletWithNewsJoinsAFollowingSessionAheadOfALongDrain(t *testing.T) {
	f := newTronSweepFixture(t)
	f.seedTronWallets(t, 1, 120)
	f.store.balanceSkipQuietPeriod = time.Second
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.worker.PlanNext(ctx); err != nil {
		t.Fatal(err)
	}
	long := uuid.MustParse(f.text(t, `SELECT id::text FROM evm_sweep_sessions WHERE blockchain_id = ? AND status = 'planned'`,
		f.blockchainID))
	// The long session read the paid wallet as reservation would, and its money moved since: news.
	testutil.MustExec(t, f.db, `UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = 'zero_balance',
		updated_at = clock_timestamp() WHERE session_id = ? AND deposit_wallet_id = ?`, long, f.depositID)
	f.secondDeposit(t)
	backlog := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE session_id = ? AND status = 'queued'`, long)
	if backlog != 120 {
		t.Fatalf("premise: the long session holds %d queued wallets, want 120", backlog)
	}

	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_sessions WHERE blockchain_id = ?`, f.blockchainID); got != 1 {
		t.Fatalf("a drain younger than the quiet period let %d sessions open, want it alone", got)
	}
	time.Sleep(1200 * time.Millisecond)
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.worker.PlanNext(ctx); err != nil {
		t.Fatal(err)
	}
	following := f.text(t, `SELECT COALESCE((SELECT string_agg(deposit_wallet_id::text || '/' || status, ',')
		FROM evm_sweep_items WHERE session_id IN (SELECT id FROM evm_sweep_sessions WHERE blockchain_id = ? AND id <> ?)), '-')`,
		f.blockchainID, long)
	if following != f.depositID.String()+"/queued" {
		t.Fatalf("the following session holds %s, want the wallet with news alone, queued", following)
	}

	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.newestItem(t, f.depositID); got != "reserved" {
		t.Fatalf("the first reservation behind a backlog of %d left the wallet with news %q, want it reserved first",
			backlog, got)
	}
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE session_id = ? AND status = 'queued'`, long); got != backlog {
		t.Fatalf("the long session's backlog moved to %d before the wallet with news, want %d", got, backlog)
	}
}

// One session of an asset plans at a time: another is refused while one is queued or planning.
func TestOnlyOneSessionOfAnAssetPlansAtATime(t *testing.T) {
	t.Parallel()
	f := newTronSweepFixture(t)
	f.store.balanceSkipQuietPeriod = time.Millisecond
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_sessions WHERE blockchain_id = ?`, f.blockchainID); got != 1 {
		t.Fatalf("two session ticks over a queued session left %d sessions, want one", got)
	}
	_, err := f.store.QueueSession(ctx, QueueSessionRequest{
		BlockchainID: f.blockchainID, ChainAssetID: f.nativeAsset, RequestToken: uuid.New(), CreatedBy: "second",
	})
	if !errors.Is(err, ErrSessionConflict) {
		t.Fatalf("a second session over a queued one = %v, want the database's conflict", err)
	}
}

// The following window reads the following session's own items, not the long drain's, on a young network's
// statistics, and the reservation takes the following item first.
func TestTheFollowingWindowReadsItsOwnItemsOnly(t *testing.T) {
	t.Parallel()
	f := youngTronNetwork(t, sessionScaleWallets+1)
	ctx := context.Background()
	planned := func(sessionID uuid.UUID) {
		t.Helper()
		if _, err := f.store.ClaimPlanningForNetworks(ctx, "scale-planner", time.Minute,
			[]uuid.UUID{f.blockchainID}); err != nil {
			t.Fatal(err)
		}
		testutil.MustExec(t, f.db, `UPDATE evm_sweep_sessions SET status = 'planned', planning_cursor = NULL,
			lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL WHERE id = ?`, sessionID)
	}
	long := f.queuedSession(t)
	f.enrollTronWallets(t, long, 1, sessionScaleWallets)
	planned(long)
	following, err := f.store.QueueSession(ctx, QueueSessionRequest{
		BlockchainID: f.blockchainID, ChainAssetID: f.nativeAsset, RequestToken: uuid.New(), CreatedBy: "following",
	})
	if err != nil {
		t.Fatalf("a session beside a planned one: %v", err)
	}
	f.enrollTronWallets(t, following.ID, sessionScaleWallets+1, sessionScaleWallets+1)
	planned(following.ID)
	news := uuid.MustParse(f.text(t, `SELECT md5('scale-deposit' || ?::int)::uuid::text`, sessionScaleWallets+1))
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		before := rowsRead(t, tx, "evm_sweep_items")
		candidate, found, err := nextReservableSweepItem(ctx, tx, []uuid.UUID{f.blockchainID}, TronProfile.Namespace,
			tronSweepStandards, time.Minute, nil)
		if err != nil || !found || candidate.DepositWalletID != news {
			t.Fatalf("the window picked %v (found %t, %v), want the following session's wallet %s",
				candidate.DepositWalletID, found, err, news)
		}
		if read := rowsRead(t, tx, "evm_sweep_items") - before; read > 4*sweepReservationCandidateWindow {
			t.Errorf("the windows read %d items beside a drain of %d, want about the first's %d", read,
				sessionScaleWallets, sweepReservationCandidateWindow)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
