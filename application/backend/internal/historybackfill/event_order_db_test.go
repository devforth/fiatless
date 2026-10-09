package historybackfill_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/walletallocation"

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
	assertNoTwoWalletEventsShareAMillisecond(t, fixture, walletID)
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

// customer-addresses.md: a history event reports one read. A stream completing after its sibling failed the address's
// history announces only itself, so the newest event says completed while getWallet says failed.
func TestAStreamCompletingAfterItsSiblingFailedLeavesTheHistoryStatusToGetWallet(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	walletID, store, nativeJob, tokenJob := claimBothStreams(t, fixture)
	ctx := context.Background()
	if err := store.Fail(ctx, *nativeJob, historybackfill.SafeError{
		Code: "history_backfill_provider_unavailable", PublicMessage: "Wallet history synchronization failed.",
	}); err != nil {
		t.Fatalf("fail the native stream: %v", err)
	}
	if err := store.Complete(ctx, *tokenJob); err != nil {
		t.Fatalf("complete the token stream: %v", err)
	}
	want := []string{"wallet.history_sync.stream_completed/completed"}
	if got := testutil.MerchantEndStates(t, fixture.db, "deposit_wallet", walletID.String()); !slices.Equal(got, want) {
		t.Fatalf("the newest wallet event is %v, want only the token read's %v", got, want)
	}
	api, err := repositories.NewSQLExternalAPIStore(fixture.db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	wallet, err := api.GetDepositWallet(ctx, walletID)
	if err != nil || wallet.HistorySyncStatus != models.DepositHistorySyncStatusFailed {
		t.Fatalf("getWallet's history status = %+v, %v; want failed", wallet, err)
	}
}

func assertNoTwoWalletEventsShareAMillisecond(t *testing.T, fixture *enrollmentFixture, walletID uuid.UUID) {
	t.Helper()
	var shared int64
	if err := fixture.db.Raw(`SELECT count(*) - count(DISTINCT date_trunc('milliseconds', occurred_at)) FROM outbox_events
		WHERE aggregate_type = 'deposit_wallet' AND aggregate_id = ?`, walletID.String()).Scan(&shared).Error; err != nil {
		t.Fatal(err)
	}
	if shared != 0 {
		t.Fatalf("%d of the wallet's events share a millisecond with another", shared)
	}
}

// Activation queues both streams and then writes wallet.activated, all in one transaction, so it reads last.
func TestAnAddressActivatedWithItsHistoryQueuedEndsActiveInEveryDeliveryOrder(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	fixture.index++
	walletID, address := uuid.New(), fmt.Sprintf("0x%040x", fixture.index)
	mustCreate(t, fixture.db, &models.Wallet{
		ID: walletID, Address: address, MetaID: fixture.metaID, Index: fixture.index,
		DerivationPath: fmt.Sprintf("m/44'/60'/0'/0/%d", fixture.index),
	})
	now := time.Now().UTC()
	mustCreate(t, fixture.db, &models.DepositWallet{
		ID: walletID, BlockchainID: fixture.blockchainID, ExternalID: "activation-order-" + walletID.String(),
		RequestedAddressType: "evm_hex", Status: models.DepositWalletStatusQueued,
		HistorySyncStatus: models.DepositHistorySyncStatusPending, MaxAttempts: 5, NextAttemptAt: &now,
		RequestedBy: "activation-order-test", CreatedAt: now, UpdatedAt: now,
	})
	mustCreate(t, fixture.db, &models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: fixture.blockchainID,
		ChainAssetID: fixture.assetID, AllowlistRevision: 1, CreatedAt: now,
	})
	requestERC20(t, fixture, walletID)

	allocations, err := walletallocation.NewSQLStore(fixture.db, fixture.enqueuer(t))
	if err != nil {
		t.Fatalf("compose the allocation store: %v", err)
	}
	ctx := context.Background()
	job, err := allocations.Claim(ctx, "activation-order", []uuid.UUID{fixture.blockchainID}, time.Minute)
	if err != nil || job == nil {
		t.Fatalf("claim the queued wallet: job=%v err=%v", job, err)
	}
	if err := allocations.Complete(ctx, *job, walletallocation.Allocation{
		WalletID: walletID, Address: address, ActualAddressType: "evm_hex",
	}); err != nil {
		t.Fatalf("activate the wallet: %v", err)
	}
	var written string
	if err := fixture.db.Raw(`SELECT string_agg(event_type, ',' ORDER BY occurred_at) FROM outbox_events
		WHERE aggregate_type = 'deposit_wallet' AND aggregate_id = ?`, walletID.String()).Scan(&written).Error; err != nil {
		t.Fatal(err)
	}
	if written != "wallet.allocation.started,wallet.history_sync.queued,wallet.history_sync.queued,wallet.activated" {
		t.Fatalf("the wallet's events read %s, want them in write order: both streams queued, then the activation", written)
	}
	assertNoTwoWalletEventsShareAMillisecond(t, fixture, walletID)
	want := []string{"wallet.activated/active"}
	if got := testutil.MerchantEndStates(t, fixture.db, "deposit_wallet", walletID.String()); !slices.Equal(got, want) {
		t.Fatalf("a merchant applying the docs' rule ends at %v, want only %v", got, want)
	}
}
