package historybackfill_test

import (
	"context"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"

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

// A wallet's history is the operator's to read: enrolling, walking, failing and completing it sends no merchant event.
func TestAWalletsHistorySendsTheMerchantNothing(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	walletID, store, nativeJob, tokenJob := claimBothStreams(t, fixture)
	ctx := context.Background()
	if err := store.Retry(ctx, *nativeJob, historybackfill.SafeError{
		Code: "history_backfill_provider_unavailable", PublicMessage: "Wallet history synchronization will be retried.",
		Retryable: true,
	}, time.Millisecond); err != nil {
		t.Fatalf("retry the native stream: %v", err)
	}
	if err := store.Complete(ctx, *tokenJob); err != nil {
		t.Fatalf("complete the token stream: %v", err)
	}
	if status := walletStatus(t, fixture.db, walletID); status != "running" {
		t.Fatalf("premise: the wallet's history is %q, want running with one stream left", status)
	}
	var events int64
	if err := fixture.db.Raw(`SELECT count(*) FROM outbox_events WHERE aggregate_id = ?`, walletID.String()).
		Scan(&events).Error; err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatalf("the wallet's history wrote %d outbox event(s), want none", events)
	}
}
