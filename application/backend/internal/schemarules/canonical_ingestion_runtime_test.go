package schemarules

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestCanonicalHistoryJobOwnershipAndImmutableAssetSnapshot(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewCanonicalIngestFixture(t)
	jobID := fixture.InsertHistoryJob(t, "evm_txlist", true)

	var job models.HistoryBackfillJob
	if err := fixture.DB.First(&job, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	if job.DepositWalletID == nil || *job.DepositWalletID != fixture.WalletID ||
		job.DeliveryCount != 0 || job.AttemptCount != 0 {
		t.Fatalf("canonical history job = %#v", job)
	}

	// With its asset snapshot, so only the boundary is missing.
	unbounded := job
	unbounded.ID = uuid.New()
	unbounded.Stream = "unbounded"
	unbounded.FrozenUpperBoundary = nil
	unbounded.CreatedAt = time.Time{}
	err := fixture.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Omit(clause.Associations).Create(&unbounded).Error; err != nil {
			return err
		}
		return tx.Omit(clause.Associations).Create(&models.HistoryBackfillJobAsset{
			HistoryBackfillJobID: unbounded.ID, DepositWalletID: fixture.WalletID,
			BlockchainID: fixture.BlockchainID, ChainAssetID: fixture.AssetID,
		}).Error
	})
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || refused.Code != "23502" || refused.ColumnName != "frozen_upper_boundary" {
		t.Fatalf("a history job without its frozen boundary: %v, want the NOT NULL of frozen_upper_boundary", err)
	}

	// The fixture's own wallet took index 1.
	testutil.MustExec(t, fixture.DB, `UPDATE wallet_meta SET last_index = 1 WHERE blockchain_id = ?`, fixture.BlockchainID)
	other := testutil.SeedDepositWallet(t, fixture.DB, fixture.BlockchainID, "another customer")
	testutil.RequireRefusal(t, fixture.DB.Exec(`UPDATE history_backfill_jobs SET deposit_wallet_id = ? WHERE id = ?`,
		other, jobID).Error, "23503", "fk_history_job_assets_job", "a history job moved to another customer")
	if err := fixture.DB.Model(&models.HistoryBackfillJobAsset{}).
		Where("history_backfill_job_id = ?", jobID).
		Update("chain_asset_id", uuid.New()).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("history asset mutation error = %v", err)
	}
}

func TestCanonicalCheckpointHeadsAndHealthConstraints(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewCanonicalIngestFixture(t)
	now := time.Now().UTC()
	if err := fixture.DB.Model(&models.ChainSyncCheckpoint{}).
		Where("id = ?", fixture.CheckpointID).Updates(map[string]any{
		"observed_position": 120, "observed_hash": "0xobserved",
		"safe_position": 118, "safe_hash": "0xsafe",
		"finalized_position": 115, "finalized_hash": "0xfinalized",
		"node_heads_observed_at": now, "last_successful_scan_at": now,
		"scanner_stale": false, "scanner_lag": 20,
	}).Error; err != nil {
		t.Fatalf("persist verified scanner heads: %v", err)
	}
	err := fixture.DB.Model(&models.ChainSyncCheckpoint{}).
		Where("id = ?", fixture.CheckpointID).
		Update("safe_position", 121).Error
	if err == nil {
		t.Fatal("safe head ahead of observed head unexpectedly succeeded")
	}
	// The update above satisfies every other clause, so only safe_position <= observed_position can fail.
	if got := testutil.PostgresConstraint(err); got != "ck_chain_sync_checkpoints_heads" {
		t.Fatalf("safe-ahead-of-observed was refused by %q, want ck_chain_sync_checkpoints_heads: %v", got, err)
	}
	if err := fixture.DB.Model(&models.ChainSyncCheckpoint{}).
		Where("id = ?", fixture.CheckpointID).Updates(map[string]any{
		"halted_at": now, "halt_reason": "reorg_depth_exceeded", "scanner_stale": true,
	}).Error; err != nil {
		t.Fatalf("persist scanner halt: %v", err)
	}
}
