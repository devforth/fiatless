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
//     enrollment and untouched by any of this — is claimed, which moves the
//     wallet back to 'running';
//  5. enrollment now cannot re-enqueue the failed stream, because it only
//     selects wallets at 'pending';
//  6. the token stream completes. Complete finds one unsynchronized stream (the
//     native one, whose newest generation is terminally failed) and returns
//     early, leaving the wallet at 'running'.
//
// Nothing can move it after that. No job is claimable, no completion can fire,
// and ResumeWalletHistory refuses any status but 'failed'.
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

	// 3. The operator repairs it through the real command path.
	if _, err := ops.ResumeWalletHistory(ctx, fixture.db, ops.ResumeHistoryRequest{
		DepositWalletID: walletID, Operator: "operator@example.com",
		Reason: "provider outage is over",
	}); err != nil {
		t.Fatalf("resume the wallet: %v", err)
	}
	if status := walletStatus(t, fixture.db, walletID); status != "pending" {
		t.Fatalf("resume left the wallet at %q, want pending", status)
	}

	// 4. The token stream's original job is claimed before enrollment re-runs.
	tokenJob, err := store.Claim(ctx, "trap-test", []historybackfill.AdapterKey{token}, time.Minute)
	if err != nil || tokenJob == nil {
		t.Fatalf("claim the token stream: job=%v err=%v", tokenJob, err)
	}

	// 5. Enrollment can no longer see the wallet, so the failed native stream
	//    never gets its next generation.
	if _, err := fixture.enqueuer(t).EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5,
	); err != nil {
		t.Fatalf("second enrollment pass: %v", err)
	}
	if state := fixture.state(t, walletID); state.Jobs != 2 {
		t.Fatalf("enrollment created a replacement generation (%d jobs); the trap "+
			"this test exists for is no longer reproduced here", state.Jobs)
	}

	// 6. The token stream completes.
	if err := store.Complete(ctx, *tokenJob); err != nil {
		t.Fatalf("complete the token stream: %v", err)
	}

	// The wallet must not be left in a state nothing can move.
	status := walletStatus(t, fixture.db, walletID)
	if status == "running" {
		// Prove it really is terminal before naming it, so this cannot fail on a
		// transient ordering difference.
		claimed, claimErr := store.Claim(ctx, "trap-test",
			[]historybackfill.AdapterKey{native, token}, time.Minute)
		if claimed != nil {
			t.Fatalf("wallet is running and a job WAS claimable (%s/%s); the "+
				"reproduction is wrong", claimed.Provider, claimed.Stream)
		}
		if claimErr != nil && !errors.Is(claimErr, historybackfill.ErrNoJob) {
			t.Fatalf("claim probe failed for an unrelated reason: %v", claimErr)
		}
		_, resumeErr := ops.ResumeWalletHistory(ctx, fixture.db, ops.ResumeHistoryRequest{
			DepositWalletID: walletID, Operator: "operator@example.com",
			Reason: "get it moving again",
		})
		if !errors.Is(resumeErr, ops.ErrHistoryNotFailed) {
			t.Fatalf("the wallet is stuck at running but resume answered %v", resumeErr)
		}
		t.Fatal("the wallet is trapped at history_sync_status='running' with no " +
			"claimable job, no transition that can fire, and history-resume " +
			"refusing it. Every consolidation query requires 'completed', so its " +
			"deposits are permanently unsweepable and nothing reports it")
	}
	// 'failed' is the honest answer: one stream really did fail and was never
	// repaired. It is also operable — history-resume accepts it, and with the
	// sibling now completed no job can steal the 'pending' window again.
	if status != "failed" {
		t.Fatalf("wallet status = %q; want failed, the operable state that "+
			"describes a stream whose latest word is a failure", status)
	}
	if _, err := ops.ResumeWalletHistory(ctx, fixture.db, ops.ResumeHistoryRequest{
		DepositWalletID: walletID, Operator: "operator@example.com",
		Reason: "retry the native stream",
	}); err != nil {
		t.Fatalf("the repaired state is not resumable: %v", err)
	}

	// The transition must carry its EVIDENCE. Every other terminal history
	// transition appends wallet.history_sync.failed in the same transaction; this
	// branch did not until a separate verifier pointed it out, so a wallet moved
	// to 'failed' with nothing reporting it — the silent state this unit exists
	// to remove.
	// Keyed on the TOKEN job specifically. Counting events for the wallet would
	// be vacuous: the native stream's earlier Exhaust already wrote one, so
	// "at least one exists" passes even when this branch writes nothing. The
	// deduplication key carries the job id, which is what distinguishes the two.
	var branchEvents int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM outbox_events
		 WHERE aggregate_type = 'deposit_wallet' AND aggregate_id = ?
		   AND event_type = 'wallet.history_sync.failed'
		   AND deduplication_key LIKE ?
	`, walletID.String(), "history_job:"+tokenJob.ID.String()+":%").
		Scan(&branchEvents).Error; err != nil {
		t.Fatalf("count this branch's history failure events: %v", err)
	}
	if branchEvents != 1 {
		t.Fatalf("the completing stream moved the wallet to 'failed' and wrote %d "+
			"outbox events for its own job, want 1: every other terminal history "+
			"transition appends its evidence in the same transaction, and without "+
			"it nothing downstream reports the state", branchEvents)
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
