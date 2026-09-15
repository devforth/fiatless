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

// noPageWriter satisfies the store's writer dependency. No test here commits a
// page: the trap is built entirely out of claim, terminal failure, resume and
// completion.
type noPageWriter struct{}

func (noPageWriter) WriteHistoryPage(
	context.Context, *gorm.DB, historybackfill.Job, historybackfill.Page,
) error {
	return nil
}

// requestERC20 gives the wallet a second history stream.
//
// The base fixture requests only the native asset, and EVM plans evm_tokentx
// only for a wallet that actually wants an ERC-20 — so without this the
// enrollment produces one job and the two-stream trap cannot form. The asset
// key and identity come from assets.NewEVMERC20 rather than being spelled out,
// so this cannot drift from what admission would have written.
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

func evmStreamKeys(blockchainID uuid.UUID) (native, token historybackfill.AdapterKey) {
	return historybackfill.AdapterKey{
		BlockchainID: blockchainID, Provider: "etherscan_v2", Stream: "evm_txlist",
	}, historybackfill.AdapterKey{
		BlockchainID: blockchainID, Provider: "etherscan_v2", Stream: "evm_tokentx",
	}
}

// TestAResumedWalletCannotBeTrappedAtRunning covers the one state a deposit
// wallet must never reach: history_sync_status='running' with no claimable job,
// no transition that can fire, and the operator's only repair command refusing
// it (R1).
//
// Six consolidation queries require history_sync_status='completed', so a
// wallet stuck anywhere else is silently unsweepable — its deposits accumulate
// and are never moved to the treasury, with nothing reporting a problem.
//
// The sequence is ordinary, not adversarial. EVM has two history streams, and
// they finish independently:
//
//  1. the native stream is claimed, which moves the wallet to 'running';
//  2. it fails terminally, which moves the wallet to 'failed' — operable;
//  3. an operator runs `fiatless history-resume`, which moves it to 'pending'
//     and relies on the chain module's enrollment task to re-enqueue at the
//     next generation;
//  4. before that task runs, the token stream's job — queued since the original
//     enrollment and untouched by any of this — used to be claimed, which moved
//     the wallet back to 'running' where enrollment (which selects 'pending')
//     could not see it; when it completed, Complete found the native stream's
//     newest generation terminally failed and had to fail the wallet again
//     (history_backfill_stream_unrepaired), so the operator resumed twice.
//     On Sepolia (2026-09-15) that is exactly what happened. The resume now
//     ends the failed generation's live jobs in its own transaction, so the
//     token job is not claimable;
//  5. enrollment sees the wallet at 'pending' and opens the next generation
//     for both streams;
//  6. the next generation completes like a new wallet's would.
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
		t.Fatalf("enrollment created %d jobs, want 2; this test needs both EVM "+
			"streams to reproduce the trap", state.Jobs)
	}

	store, err := historybackfill.NewSQLStore(fixture.db, noPageWriter{})
	if err != nil {
		t.Fatalf("construct the history store: %v", err)
	}
	native, token := evmStreamKeys(fixture.blockchainID)

	// 1 + 2. The native stream is claimed and fails terminally.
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

	// 3. The operator repairs it through the real command path. The resume
	//    also ends the failed generation's live jobs: the token stream's job,
	//    queued since the original enrollment.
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

	// 4. The token stream's original job can no longer be claimed ahead of the
	//    enrollment task, so nothing takes the wallet back to 'running'.
	stale, err := store.Claim(ctx, "trap-test", []historybackfill.AdapterKey{token}, time.Minute)
	if stale != nil || (err != nil && !errors.Is(err, historybackfill.ErrNoJob)) {
		t.Fatalf("the failed generation's token job was claimed after the resume: job=%v err=%v", stale, err)
	}
	if status := walletStatus(t, fixture.db, walletID); status != "pending" {
		t.Fatalf("a claim probe moved the resumed wallet to %q", status)
	}

	// 5. Enrollment sees the wallet and opens the next generation for both
	//    streams.
	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
	); err != nil {
		t.Fatalf("second enrollment pass: %v", err)
	}
	if state := fixture.state(t, walletID); state.Jobs != 4 {
		t.Fatalf("the second enrollment pass left %d jobs, want 4: the failed "+
			"generation's two and a replacement for both streams", state.Jobs)
	}

	// 6. The next generation runs to completion like a new wallet's.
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

// TestTwoReplicasFinishingOneWalletDoNotRollEachOtherBack covers the ordering a
// separate verifier reproduced against a real database (R1).
//
// Claim only requires the WALLET to be at pending/running, so two replicas may
// legally hold one wallet's two streams at once. If replica B exhausts its
// stream first — setting the wallet 'failed' — then replica A's completing
// stream used to find its own wallet UPDATE matching no row, error, and roll the
// entire Complete transaction back: A's page work discarded and its job left
// 'running' with the attempt uncharged.
//
// Reaching the same terminal state by another route is not a conflict.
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

	// B finishes first, terminally.
	if err := store.Exhaust(ctx, *replicaB, historybackfill.SafeError{
		Code:          "history_backfill_provider_unavailable",
		PublicMessage: "Wallet history synchronization failed.",
	}); err != nil {
		t.Fatalf("replica B exhaust: %v", err)
	}
	if status := walletStatus(t, fixture.db, walletID); status != "failed" {
		t.Fatalf("after B exhausted, wallet is %q, want failed", status)
	}

	// A now completes its stream. This must NOT roll back.
	if err := store.Complete(ctx, *replicaA); err != nil {
		t.Fatalf("replica A's completion was rolled back by B's terminal state: %v. "+
			"A's imported page is discarded and its job stays 'running' with the "+
			"attempt uncharged", err)
	}

	// A's stream is recorded as completed, and the wallet keeps the truthful
	// terminal state B wrote.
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
