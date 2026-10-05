package historybackfill_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// A pin behind the scanner is walked at the scanner's revision, so that revision must still list the asset.
func TestARequestedAssetTheScannersRevisionDoesNotListIsRefusedForGood(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)
	enqueuer := fixture.enqueuer(t)

	// The fixture's revision 2 lists nothing.
	unlisted := fixture.seedWallet(t, "unlisted", base, 1)
	testutil.MustExec(t, fixture.db, `
		UPDATE chain_sync_checkpoints SET allowlist_revision = 2 WHERE blockchain_id = ?`, fixture.blockchainID)
	if _, err := enqueuer.EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5); err == nil ||
		!strings.Contains(err.Error(), "history_asset_not_in_manifest") {
		t.Fatalf("pass error = %v, want history_asset_not_in_manifest", err)
	}
	if state := fixture.state(t, unlisted); state.SyncStatus != "failed" || state.Jobs != 0 ||
		state.FailureCode == nil || *state.FailureCode != "history_asset_not_in_manifest" {
		t.Fatalf("unlisted wallet after one pass = %#v, want failed at once with no job: waiting cannot "+
			"list an asset in a published revision", state)
	}

	mustCreate(t, fixture.db, &models.AssetAllowlistRevision{
		BlockchainID: fixture.blockchainID, Revision: 3,
		Manifest:    datatypes.JSON([]byte(fmt.Sprintf(`[{"asset_id":%q}]`, fixture.assetID))),
		AssetCount:  1,
		ContentHash: fmt.Sprintf("sha256:enroll-%s-3", fixture.blockchainID),
		CreatedBy:   "enrollment-test", ActivatedAt: time.Now().UTC(),
	})
	testutil.MustExec(t, fixture.db, `
		UPDATE chain_sync_checkpoints SET allowlist_revision = 3 WHERE blockchain_id = ?`, fixture.blockchainID)
	listed := fixture.seedWallet(t, "listed", base.Add(time.Second), 1)
	if _, err := enqueuer.EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5); err != nil {
		t.Fatalf("pass with the asset listed: %v", err)
	}
	if state := fixture.state(t, listed); state.Jobs != 1 {
		t.Fatalf("a wallet pinned at 1 under a scanner at 3 that lists its asset = %#v, want enrolled", state)
	}
}

func TestAHistorySnapshotPinnedAboveItsJobIsRefused(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)

	behind := fixture.seedWallet(t, "behind", base, 1)
	behindJob := seedDepositHistoryJob(t, fixture, behind, 2, fixture.assetID, 1)
	rows, err := historybackfill.LoadHistoryAssetRows(ctx, fixture.db, historybackfill.Job{
		ID: behindJob, BlockchainID: fixture.blockchainID, AllowlistRevision: 2,
	})
	if err != nil || len(rows) != 1 || rows[0].AllowlistRevision != 1 {
		t.Fatalf("a snapshot pinned at 1 under a job at 2 = %+v, %v; want it loaded with its pin", rows, err)
	}

	ahead := fixture.seedWallet(t, "ahead", base.Add(time.Second), 0)
	requestRevisionTwoAsset(t, fixture, ahead)
	var tokenID uuid.UUID
	if err := fixture.db.Raw(`
		SELECT chain_asset_id FROM deposit_wallet_requested_assets WHERE deposit_wallet_id = ?`,
		ahead).Row().Scan(&tokenID); err != nil || tokenID == uuid.Nil {
		t.Fatalf("read the revision-2 asset: %v", err)
	}
	aheadJob := seedDepositHistoryJob(t, fixture, ahead, 1, tokenID, 2)
	if _, err := historybackfill.LoadHistoryAssetRows(ctx, fixture.db, historybackfill.Job{
		ID: aheadJob, BlockchainID: fixture.blockchainID, AllowlistRevision: 1,
	}); err == nil || !strings.Contains(err.Error(), "history asset row has an invalid identity or revision") {
		t.Fatalf("a snapshot pinned at 2 under a job at 1 = %v, want refused: revision 1 cannot list it", err)
	}
}

// One commit: history_backfill_jobs_require_assets refuses a job without assets.
func seedDepositHistoryJob(
	t *testing.T, fixture *enrollmentFixture, walletID uuid.UUID,
	jobRevision int64, assetID uuid.UUID, assetRevision int64,
) uuid.UUID {
	t.Helper()
	jobID, now := uuid.New(), time.Now().UTC()
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO history_backfill_jobs (
				id, wallet_id, blockchain_id, job_protocol, deposit_wallet_id,
				provider, stream, generation, frozen_upper_boundary, boundary_captured_at,
				opaque_cursor, allowlist_revision, status, attempt_count, delivery_count,
				max_attempts, next_attempt_at, created_at, updated_at
			) VALUES (?, ?, ?, 1, ?, 'etherscan_v2', 'evm_txlist', 1,
				'{"position": 100}'::jsonb, ?, '{}'::jsonb, ?, 'pending', 0, 0, 4, ?, ?, ?)`,
			jobID, walletID, fixture.blockchainID, walletID, now, jobRevision, now, now, now).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO history_backfill_job_assets (
				history_backfill_job_id, deposit_wallet_id, blockchain_id, chain_asset_id,
				allowlist_revision, created_at
			) VALUES (?, ?, ?, ?, ?, ?)`,
			jobID, walletID, fixture.blockchainID, assetID, assetRevision, now).Error
	}); err != nil {
		t.Fatalf("seed a history job at revision %d: %v", jobRevision, err)
	}
	return jobID
}
