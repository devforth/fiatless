package historybackfill_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"fiatless/internal/historybackfill"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// A wallet with both EVM streams claimed: each stream's job is running.
func claimBothStreams(t *testing.T, fixture *enrollmentFixture) (uuid.UUID, *historybackfill.SQLStore, *historybackfill.Job, *historybackfill.Job) {
	t.Helper()
	ctx := context.Background()
	walletID := fixture.seedWallet(t, "event-order", time.Now().UTC().Add(-time.Hour), 1)
	requestERC20(t, fixture, walletID)
	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5); err != nil {
		t.Fatalf("enroll the wallet: %v", err)
	}
	store, err := historybackfill.NewSQLStore(fixture.db, noPageWriter{})
	if err != nil {
		t.Fatalf("construct the history store: %v", err)
	}
	native, token := evmStreamKeys(fixture.blockchainID)
	nativeJob, err := store.Claim(ctx, "event-order", []historybackfill.AdapterKey{native}, time.Minute)
	if err != nil || nativeJob == nil {
		t.Fatalf("claim the native stream: job=%v err=%v", nativeJob, err)
	}
	tokenJob, err := store.Claim(ctx, "event-order", []historybackfill.AdapterKey{token}, time.Minute)
	if err != nil || tokenJob == nil {
		t.Fatalf("claim the token stream: job=%v err=%v", tokenJob, err)
	}
	return walletID, store, nativeJob, tokenJob
}

// The last stream completes the wallet in the same transaction; a merchant must still end at the wallet's completion.
func TestAWalletsLastStreamToCompleteEndsAtTheWalletsCompletionInEveryDeliveryOrder(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	walletID, store, nativeJob, tokenJob := claimBothStreams(t, fixture)
	for _, job := range []*historybackfill.Job{nativeJob, tokenJob} {
		if err := store.Complete(context.Background(), *job); err != nil {
			t.Fatalf("complete %s: %v", job.Stream, err)
		}
	}
	if status := walletStatus(t, fixture.db, walletID); status != "completed" {
		t.Fatalf("premise: the wallet's history is %q, want completed", status)
	}
	// Enrollment queued both streams at one time too.
	var shared int64
	if err := fixture.db.Raw(`SELECT count(*) - count(DISTINCT occurred_at) FROM outbox_events
		WHERE aggregate_type = 'deposit_wallet' AND aggregate_id = ?`, walletID.String()).Scan(&shared).Error; err != nil {
		t.Fatal(err)
	}
	if shared != 0 {
		t.Fatalf("%d of the wallet's events share a time with another", shared)
	}
	want := []string{"wallet.history_sync.completed/completed"}
	if got := testutil.MerchantEndStates(t, fixture.db, "deposit_wallet", walletID.String()); !slices.Equal(got, want) {
		t.Fatalf("a merchant applying the docs' rule ends at %v, want only %v", got, want)
	}
}

// A stream completing beside an unrepaired one fails the wallet in the same transaction; a merchant must end at failed.
func TestAStreamCompletingBesideAnUnrepairedOneEndsAtTheWalletsFailureInEveryDeliveryOrder(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	walletID, store, nativeJob, tokenJob := claimBothStreams(t, fixture)
	// As a resume leaves a stream it has not reopened.
	if err := fixture.db.Exec(`
		UPDATE history_backfill_jobs
		   SET status = 'cancelled', completed_at = clock_timestamp(), updated_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL
		 WHERE id = ?`, nativeJob.ID).Error; err != nil {
		t.Fatalf("end the native stream unrepaired: %v", err)
	}
	if err := store.Complete(context.Background(), *tokenJob); err != nil {
		t.Fatalf("complete the token stream: %v", err)
	}
	if status := walletStatus(t, fixture.db, walletID); status != "failed" {
		t.Fatalf("premise: the wallet's history is %q, want failed", status)
	}
	want := []string{"wallet.history_sync.failed/failed"}
	if got := testutil.MerchantEndStates(t, fixture.db, "deposit_wallet", walletID.String()); !slices.Equal(got, want) {
		t.Fatalf("a merchant applying the docs' rule ends at %v, want only %v", got, want)
	}
}
