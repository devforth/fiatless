package schemarules

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func stringPtr(value string) *string { return &value }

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

	if err := fixture.DB.Model(&models.HistoryBackfillJob{}).
		Where("id = ?", jobID).Update("deposit_wallet_id", uuid.New()).Error; err == nil ||
		!strings.Contains(err.Error(), "immutable") {
		t.Fatalf("history ownership mutation error = %v", err)
	}
	if err := fixture.DB.Model(&models.HistoryBackfillJobAsset{}).
		Where("history_backfill_job_id = ?", jobID).
		Update("chain_asset_id", uuid.New()).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("history asset mutation error = %v", err)
	}

	fixture.InsertHistoryJob(t, "evm_txlistinternal", false)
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

func TestCanonicalObservationAndConflictEvidenceAreFenced(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewCanonicalIngestFixture(t)
	event := models.ChainEvent{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID,
		BlockPosition: int64Ptr(100), BlockHash: stringPtr("0xblock100"),
		EventKey: "evm:0xabc:native:root", TxID: "0xabc", EventKind: "native_transfer",
		Source: models.ChainEventSourceIndexer, Status: models.ChainEventStatusObserved,
		Finality: models.ChainFinalityProvisional, AllowlistRevision: 1,
		Metadata: datatypes.JSON([]byte(`{}`)),
	}
	if err := fixture.DB.Omit(clause.Associations).Create(&event).Error; err != nil {
		t.Fatalf("seed canonical event: %v", err)
	}
	digest := sha256.Sum256([]byte("canonical-event-content"))
	observation := models.ChainEventObservation{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID, ChainEventID: event.ID,
		Source: models.ChainEventSourceIndexer, Provider: "etherscan_v2",
		ObservationKey: "evm_txlist:0xblock100", BlockPosition: 100, BlockHash: "0xblock100",
		ContentHash: digest[:], Metadata: datatypes.JSON([]byte(`{"page":1}`)),
	}
	if err := fixture.DB.Omit(clause.Associations).Create(&observation).Error; err != nil {
		t.Fatalf("insert event observation: %v", err)
	}
	otherDigest := sha256.Sum256([]byte("different-content"))
	if err := fixture.DB.Model(&models.ChainEventObservation{}).
		Where("id = ?", observation.ID).Update("content_hash", otherDigest[:]).Error; err == nil ||
		!strings.Contains(err.Error(), "immutable") {
		t.Fatalf("observation content mutation error = %v", err)
	}

	invalidConflict := models.ChainIngestConflict{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID, EventKey: event.EventKey,
		IncumbentSource: models.ChainEventSourceIndexer, ObservedSource: models.ChainEventSourceNode,
		IncumbentContentHash: digest[:], ObservedContentHash: digest[:], Details: datatypes.JSON([]byte(`{}`)),
	}
	if err := fixture.DB.Omit(clause.Associations).Create(&invalidConflict).Error; err == nil {
		t.Fatal("conflict with identical digests unexpectedly succeeded")
	} else if got := testutil.PostgresConstraint(err); got != "ck_chain_ingest_conflicts_contents_differ" {
		t.Fatalf("identical-digest conflict was refused by %q, want ck_chain_ingest_conflicts_contents_differ: %v", got, err)
	}
	conflict := invalidConflict
	conflict.ID = uuid.New()
	conflict.ObservedContentHash = otherDigest[:]
	if err := fixture.DB.Omit(clause.Associations).Create(&conflict).Error; err != nil {
		t.Fatalf("insert ingest conflict: %v", err)
	}
	// Evidence the runtime only appends: one row an event, never changed or removed.
	duplicate := conflict
	duplicate.ID = uuid.New()
	if err := fixture.DB.Omit(clause.Associations).Create(&duplicate).Error; err == nil {
		t.Fatal("a second conflict for one event unexpectedly succeeded")
	} else if got := testutil.PostgresConstraint(err); got != "uq_chain_ingest_conflicts_event" {
		t.Fatalf("a second conflict for one event was refused by %q, want uq_chain_ingest_conflicts_event: %v", got, err)
	}
	var mutable bool
	if err := fixture.DB.Raw(`SELECT has_table_privilege('fiatless_runtime', 'public.chain_ingest_conflicts', 'UPDATE')
		OR has_table_privilege('fiatless_runtime', 'public.chain_ingest_conflicts', 'DELETE')`).Scan(&mutable).Error; err != nil {
		t.Fatal(err)
	}
	if mutable {
		t.Fatal("the runtime may change or remove ingest conflict evidence")
	}

	if bytes.Equal(digest[:], otherDigest[:]) {
		t.Fatal("test digests unexpectedly equal")
	}
}

func int64Ptr(value int64) *int64 { return &value }
