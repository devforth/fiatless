package historybackfill_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/assets"
	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/ops"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type noPageWriter struct{}

func (noPageWriter) WriteHistoryPage(
	context.Context, *gorm.DB, historybackfill.Job, historybackfill.Page,
) error {
	return nil
}

// requestERC20 gives the wallet a second history stream: the fixture plans its token stream only for an ERC-20.
func requestERC20(t *testing.T, fixture *enrollmentFixture, walletID uuid.UUID) {
	t.Helper()
	canonical, err := assets.NewEVMERC20("0x00000000000000000000000000000000000000BE")
	if err != nil {
		t.Fatalf("build the canonical ERC-20 identity: %v", err)
	}
	decimals := 6
	assetID := uuid.New()
	mustCreate(t, fixture.db, &models.CanonicalAsset{
		ID: assetID, CoinID: fixture.coinID, BlockchainID: fixture.blockchainID,
		AssetKey:    string(canonical.Key()),
		Standard:    models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity:           datatypes.JSON(canonical.IdentityJSON()),
		RegisteredRevision: 1,
	})
	verifiedPosition := int64(1)
	mustCreate(t, fixture.db, &models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: fixture.blockchainID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 1,
		VerifiedPosition: &verifiedPosition,
		Verification:     datatypes.JSON([]byte(`{"test":true}`)),
	})
	mustCreate(t, fixture.db, &models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: fixture.blockchainID,
		ChainAssetID: assetID, AllowlistRevision: 1, CreatedAt: time.Now().UTC(),
	})
}

// The enrollment fixture's two streams.
func evmStreamKeys(blockchainID uuid.UUID) (native, token historybackfill.AdapterKey) {
	return historybackfill.AdapterKey{
		BlockchainID: blockchainID, Provider: "test_history", Stream: "native_history",
	}, historybackfill.AdapterKey{
		BlockchainID: blockchainID, Provider: "test_history", Stream: "token_history",
	}
}

// Two streams finish independently: the resume must cancel the failed generation's live jobs, or
// the token job re-claims the wallet to 'running', where neither enrollment nor resume can reach it.
func TestAResumedWalletCannotBeTrappedAtRunning(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	ctx := context.Background()
	walletID := fixture.seedWallet(t, "trapped", time.Now().UTC().Add(-time.Hour), 1)
	requestERC20(t, fixture, walletID)

	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
	); err != nil {
		t.Fatalf("enroll the wallet: %v", err)
	}
	if state := fixture.state(t, walletID); state.Jobs != 2 {
		t.Fatalf("enrollment created %d jobs, want 2; this test needs both "+
			"streams to reproduce the trap", state.Jobs)
	}

	store, err := historybackfill.NewSQLStore(fixture.db, noPageWriter{})
	if err != nil {
		t.Fatalf("construct the history store: %v", err)
	}
	native, token := evmStreamKeys(fixture.blockchainID)

	nativeJob, err := store.Claim(ctx, "trap-test", []historybackfill.AdapterKey{native}, time.Minute)
	if err != nil || nativeJob == nil {
		t.Fatalf("claim the native stream: job=%v err=%v", nativeJob, err)
	}
	if status := walletStatus(t, fixture.db, walletID); status != "running" {
		t.Fatalf("claiming left the wallet at %q, want running", status)
	}
	if err := store.Exhaust(ctx, *nativeJob, historybackfill.SafeError{
		Code:          "history_backfill_provider_unavailable",
		PublicMessage: "Wallet history synchronization failed.",
	}); err != nil {
		t.Fatalf("exhaust the native stream: %v", err)
	}
	if status := walletStatus(t, fixture.db, walletID); status != "failed" {
		t.Fatalf("a terminal stream failure left the wallet at %q, want failed", status)
	}

	resumed, err := ops.ResumeWalletHistory(ctx, fixture.db, ops.ResumeHistoryRequest{
		DepositWalletID: walletID, Operator: "operator@example.com",
		Reason: "provider outage is over",
	})
	if err != nil {
		t.Fatalf("resume the wallet: %v", err)
	}
	if resumed.CancelledJobs != 1 {
		t.Fatalf("the resume cancelled %d live jobs, want the token stream's", resumed.CancelledJobs)
	}
	if status := walletStatus(t, fixture.db, walletID); status != "pending" {
		t.Fatalf("resume left the wallet at %q, want pending", status)
	}

	stale, err := store.Claim(ctx, "trap-test", []historybackfill.AdapterKey{token}, time.Minute)
	if stale != nil || (err != nil && !errors.Is(err, historybackfill.ErrNoJob)) {
		t.Fatalf("the failed generation's token job was claimed after the resume: job=%v err=%v", stale, err)
	}
	if status := walletStatus(t, fixture.db, walletID); status != "pending" {
		t.Fatalf("a claim probe moved the resumed wallet to %q", status)
	}

	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
	); err != nil {
		t.Fatalf("second enrollment pass: %v", err)
	}
	if state := fixture.state(t, walletID); state.Jobs != 4 {
		t.Fatalf("the second enrollment pass left %d jobs, want 4: the failed "+
			"generation's two and a replacement for both streams", state.Jobs)
	}

	for _, key := range []historybackfill.AdapterKey{native, token} {
		job, err := store.Claim(ctx, "trap-test", []historybackfill.AdapterKey{key}, time.Minute)
		if err != nil || job == nil {
			t.Fatalf("claim the next generation's %s: job=%v err=%v", key.Stream, job, err)
		}
		if job.Generation != 2 {
			t.Fatalf("claimed generation %d of %s, want 2", job.Generation, key.Stream)
		}
		if err := store.Complete(ctx, *job); err != nil {
			t.Fatalf("complete the next generation's %s: %v", key.Stream, err)
		}
	}
	if status := walletStatus(t, fixture.db, walletID); status != "completed" {
		t.Fatalf("wallet status = %q after both streams of the next generation "+
			"completed, want completed", status)
	}
}

func TestTwoReplicasFinishingOneWalletDoNotRollEachOtherBack(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	ctx := context.Background()
	walletID := fixture.seedWallet(t, "two-replicas", time.Now().UTC().Add(-time.Hour), 1)
	requestERC20(t, fixture, walletID)

	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
	); err != nil {
		t.Fatalf("enroll the wallet: %v", err)
	}
	store, err := historybackfill.NewSQLStore(fixture.db, noPageWriter{})
	if err != nil {
		t.Fatalf("construct the history store: %v", err)
	}
	native, token := evmStreamKeys(fixture.blockchainID)

	// Two replicas, one wallet, one stream each — exactly what Claim permits.
	replicaA, err := store.Claim(ctx, "replica-a", []historybackfill.AdapterKey{token}, time.Minute)
	if err != nil || replicaA == nil {
		t.Fatalf("replica A claim: job=%v err=%v", replicaA, err)
	}
	replicaB, err := store.Claim(ctx, "replica-b", []historybackfill.AdapterKey{native}, time.Minute)
	if err != nil || replicaB == nil {
		t.Fatalf("replica B claim: job=%v err=%v", replicaB, err)
	}

	if err := store.Exhaust(ctx, *replicaB, historybackfill.SafeError{
		Code:          "history_backfill_provider_unavailable",
		PublicMessage: "Wallet history synchronization failed.",
	}); err != nil {
		t.Fatalf("replica B exhaust: %v", err)
	}
	if status := walletStatus(t, fixture.db, walletID); status != "failed" {
		t.Fatalf("after B exhausted, wallet is %q, want failed", status)
	}

	if err := store.Complete(ctx, *replicaA); err != nil {
		t.Fatalf("replica A's completion was rolled back by B's terminal state: %v. "+
			"A's imported page is discarded and its job stays 'running' with the "+
			"attempt uncharged", err)
	}

	var streamStatus string
	if err := fixture.db.Raw(
		`SELECT status FROM history_backfill_jobs WHERE id = ?`, replicaA.ID,
	).Scan(&streamStatus).Error; err != nil {
		t.Fatalf("read replica A's job status: %v", err)
	}
	if streamStatus != "completed" {
		t.Fatalf("replica A's job is %q, want completed: its work was discarded",
			streamStatus)
	}
	if status := walletStatus(t, fixture.db, walletID); status != "failed" {
		t.Fatalf("wallet is %q, want failed — B's stream really did fail and "+
			"nothing here repaired it", status)
	}
}

func walletStatus(t *testing.T, db *gorm.DB, walletID uuid.UUID) string {
	t.Helper()
	var row struct {
		Status string `gorm:"column:history_sync_status"`
	}
	if err := db.Raw(
		`SELECT history_sync_status FROM deposit_wallets WHERE id = ?`, walletID,
	).Scan(&row).Error; err != nil {
		t.Fatalf("read wallet history status: %v", err)
	}
	return row.Status
}
