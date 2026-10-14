package historybackfill_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"fiatless/internal/historybackfill"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Real SQLStore on purpose: fakeStore records outcomes unconditionally and cannot express the lease fence.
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

	// Wait out the retry's backoff so Claim can take the job again. The short lease below is slept
	// out, not backdated: the schema fences a decreasing lease_expires_at.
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

// A failure after a committed page counts from one again, and its retry is still recorded; back-pressure
// spends nothing, even with one attempt left, and names its cause each time.
func TestEveryRetryIsRecordedAndBackPressureSpendsNothing(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	ctx := context.Background()
	fixture.seedWallet(t, "retries", time.Now().UTC().Add(-time.Hour), 1)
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
	claim := func() historybackfill.Job {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			job, err := store.Claim(ctx, "retries-test", []historybackfill.AdapterKey{native}, time.Minute)
			if err == nil && job != nil {
				return *job
			}
			if !errors.Is(err, historybackfill.ErrNoJob) || time.Now().After(deadline) {
				t.Fatalf("claim: job=%v err=%v", job, err)
			}
		}
	}
	retryable := historybackfill.SafeError{
		Code: "history_test_provider_unavailable", PublicMessage: "Wallet history synchronization will be retried.",
		Retryable: true,
	}
	waiting := historybackfill.BackPressure("history_test_provider_unavailable", errors.New("private cause"))
	waiting.Diagnostic = "the test provider did not answer"

	job := claim()
	if err := store.Retry(ctx, job, retryable, time.Millisecond); err != nil {
		t.Fatalf("first retry: %v", err)
	}
	job = claim()
	if err := store.CommitPage(ctx, job, historybackfill.Page{OpaqueCursor: json.RawMessage(`{"page":1}`)}); err != nil {
		t.Fatalf("commit a page: %v", err)
	}
	if err := store.Yield(ctx, job); err != nil {
		t.Fatalf("yield: %v", err)
	}
	job = claim()
	if job.AttemptCount != 0 {
		t.Fatalf("attempt_count = %d after a committed page, want 0", job.AttemptCount)
	}
	if err := store.Retry(ctx, job, retryable, time.Millisecond); err != nil {
		t.Fatalf("a failure after a committed page was not recorded: %v", err)
	}
	for job = claim(); job.AttemptCount+1 < job.MaxAttempts; job = claim() {
		if err := store.Retry(ctx, job, retryable, time.Millisecond); err != nil {
			t.Fatalf("retry at attempt %d: %v", job.AttemptCount, err)
		}
	}
	if err := store.Retry(ctx, job, retryable, time.Millisecond); err == nil {
		t.Fatalf("a retry was accepted with attempt %d of %d, which leaves no budget", job.AttemptCount, job.MaxAttempts)
	}
	spent := job.AttemptCount
	for range 3 {
		if err := store.Retry(ctx, job, *waiting, time.Millisecond); err != nil {
			t.Fatalf("back-pressure with one attempt left was refused: %v", err)
		}
		job = claim()
	}
	var row struct {
		AttemptCount int
		LastError    string
		Retries      int
	}
	if err := fixture.db.Raw(`
		SELECT job.attempt_count, job.last_error,
		       (SELECT COUNT(*) FROM outbox_events
		         WHERE event_type = 'wallet.history_sync.retry_scheduled'
		           AND payload->>'history_job_id' = job.id::text) AS retries
		FROM history_backfill_jobs AS job WHERE job.id = ?`, job.ID).Scan(&row).Error; err != nil {
		t.Fatalf("read the job: %v", err)
	}
	const named = "history backfill failed with code history_test_provider_unavailable: the test provider did not answer"
	if row.AttemptCount != spent || row.LastError != named || row.Retries != spent+3+1 {
		t.Fatalf("after three back-pressure retries: %+v, want attempt_count %d, last_error %q and %d retry events",
			row, spent, named, spent+3+1)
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
