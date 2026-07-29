package historybackfill_test

import (
	"context"
	"testing"
	"time"

	"fiatless/internal/historybackfill"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TestAttemptAccountingMovesOnlyBehindALiveLease is the real-SQLStore sibling
// the retry/exhaustion clause was missing (R1).
//
// Every attempt-accounting assertion in worker_test.go runs against fakeStore,
// which records outcomes unconditionally. The real store does not: Retry is
// fenced on `lease_expires_at > clock_timestamp()`, so an outcome written after
// the lease has lapsed matches NO row. That fence is the entire mechanism
// behind both defects found in this area — the heartbeat path that skipped
// callFailure, and a lease that can expire inside the shutdown budget — and a
// fake that cannot express it is a fake that cannot fail on either.
//
// Both directions are asserted, because only the pair is meaningful. That the
// count moves proves the retry budget is actually spent; that it does NOT move
// once the lease lapses proves the fence exists and is what silently loses an
// outcome.
func TestAttemptAccountingMovesOnlyBehindALiveLease(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	ctx := context.Background()
	fixture.seedWallet(t, "accounting", time.Now().UTC().Add(-time.Hour), 1)

	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
	); err != nil {
		t.Fatalf("enroll the wallet: %v", err)
	}
	store, err := historybackfill.NewSQLStore(fixture.db, noPageWriter{})
	if err != nil {
		t.Fatalf("construct the history store: %v", err)
	}
	native, _ := evmStreamKeys(fixture.blockchainID)
	retryable := historybackfill.SafeError{
		Code:          "history_backfill_provider_unavailable",
		PublicMessage: "Wallet history synchronization will be retried.",
		Retryable:     true,
	}

	// ── A live lease: the attempt is charged ────────────────────────────────
	const retryDelay = time.Second
	job, err := store.Claim(ctx, "accounting-test",
		[]historybackfill.AdapterKey{native}, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim: job=%v err=%v", job, err)
	}
	before := attemptCount(t, fixture.db, job.ID)
	if err := store.Retry(ctx, *job, retryable, retryDelay); err != nil {
		t.Fatalf("retry behind a live lease: %v", err)
	}
	after := attemptCount(t, fixture.db, job.ID)
	if after != before+1 {
		t.Fatalf("attempt_count %d -> %d behind a live lease, want +1: the retry "+
			"budget is what bounds this job, and a budget that never moves is a "+
			"job that retries forever", before, after)
	}

	// ── A lapsed lease: nothing is recorded ─────────────────────────────────
	//
	// The lease is SLEPT OUT rather than backdated. The schema fences a
	// decreasing lease_expires_at, so forcing expiry would test a state
	// production cannot reach — and would pass for the wrong reason.
	//
	// The retry above scheduled next_attempt_at one retryDelay out, and Claim
	// honours it — so the wait here is the job's own backoff, not a guess.
	time.Sleep(retryDelay + 250*time.Millisecond)

	const shortLease = 900 * time.Millisecond
	lapsing, err := store.Claim(ctx, "accounting-test",
		[]historybackfill.AdapterKey{native}, shortLease)
	if err != nil || lapsing == nil {
		t.Fatalf("re-claim for the expiry case: job=%v err=%v", lapsing, err)
	}
	charged := attemptCount(t, fixture.db, lapsing.ID)
	time.Sleep(shortLease + 350*time.Millisecond)

	err = store.Retry(ctx, *lapsing, retryable, time.Second)
	if err == nil {
		t.Fatal("a retry wrote its outcome after the lease had lapsed, so two " +
			"replicas can both believe they own this job")
	}
	if got := attemptCount(t, fixture.db, lapsing.ID); got != charged {
		t.Fatalf("attempt_count moved %d -> %d on a lapsed lease; the fence did "+
			"not hold", charged, got)
	}
	// The row is claimable again — which is precisely why the lost outcome
	// matters: the next claim starts from an attempt_count that was never
	// charged for the work already done.
	reclaimed, err := store.Claim(ctx, "another-replica",
		[]historybackfill.AdapterKey{native}, time.Minute)
	if err != nil || reclaimed == nil {
		t.Fatalf("the lapsed job was not reclaimable: job=%v err=%v", reclaimed, err)
	}
	if reclaimed.ID != lapsing.ID {
		t.Fatalf("reclaimed a different job (%s, want %s)", reclaimed.ID, lapsing.ID)
	}
	if got := attemptCount(t, fixture.db, reclaimed.ID); got != charged {
		t.Fatalf("attempt_count = %d after reclaim, want %d unchanged: this is the "+
			"unbounded-retry shape — delivery moves, the budget does not",
			got, charged)
	}

}

func attemptCount(t *testing.T, db *gorm.DB, jobID uuid.UUID) int {
	t.Helper()
	var row struct {
		AttemptCount int `gorm:"column:attempt_count"`
	}
	if err := db.Raw(
		`SELECT attempt_count FROM history_backfill_jobs WHERE id = ?`, jobID,
	).Scan(&row).Error; err != nil {
		t.Fatalf("read attempt_count: %v", err)
	}
	return row.AttemptCount
}
