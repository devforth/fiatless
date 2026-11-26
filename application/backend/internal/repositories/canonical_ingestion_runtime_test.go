package repositories_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type canonicalIngestFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	walletID     uuid.UUID
	checkpointID uuid.UUID
}

func newCanonicalIngestFixture(t *testing.T) canonicalIngestFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	decimals := 18
	asset := seedExternalAssetFixture(t, db, "ethereum", &decimals, ledger.AmountModelAtomicInteger)
	walletID := uuid.New()
	metaID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.WalletMeta{
		ID: metaID, MainWallet: "0x" + strings.Repeat("11", 20), BlockchainID: asset.NetworkID,
	}).Error; err != nil {
		t.Fatalf("seed canonical history wallet meta: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: "0x" + strings.Repeat("22", 20), MetaID: metaID,
		Index: 1, DerivationPath: "m/44'/60'/0'/0/1",
	}).Error; err != nil {
		t.Fatalf("seed canonical history wallet: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, BlockchainID: asset.NetworkID,
		WalletID: &walletID, ExternalID: "canonical-ingest-" + walletID.String(),
		RequestedAddressType: "evm_hex", ActualAddressType: stringPtr("evm_hex"),
		Address:           stringPtr("0x" + strings.Repeat("22", 20)),
		Status:            models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts:       10, RequestedBy: "canonical-ingest-test", CompletedAt: &now,
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed active deposit wallet: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: asset.NetworkID,
		ChainAssetID: asset.AssetID, AllowlistRevision: 1,
	}).Error; err != nil {
		t.Fatalf("seed requested history asset: %v", err)
	}
	checkpointID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: checkpointID, BlockchainID: asset.NetworkID,
		Stream: "live:evm:canonical:v1", NextPosition: 101,
		AllowlistRevision: 1, ScannerStale: true,
	}).Error; err != nil {
		t.Fatalf("seed canonical checkpoint: %v", err)
	}
	return canonicalIngestFixture{
		db: db, blockchainID: asset.NetworkID,
		assetID: asset.AssetID, walletID: walletID, checkpointID: checkpointID,
	}
}

func stringPtr(value string) *string { return &value }

func (f canonicalIngestFixture) insertHistoryJob(t *testing.T, stream string, includeAsset bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	now := time.Now().UTC()
	err := f.db.Transaction(func(tx *gorm.DB) error {
		boundaryCapturedAt := time.Now().UTC()
		job := models.HistoryBackfillJob{
			ID: id, WalletID: f.walletID,
			BlockchainID:    f.blockchainID,
			DepositWalletID: &f.walletID,
			Provider:        "etherscan_v2", Stream: stream, Generation: 1,
			FrozenUpperBoundary: datatypes.JSON([]byte(`{"position":100,"block_hash":"0xblock100"}`)),
			BoundaryCapturedAt:  &boundaryCapturedAt,
			OpaqueCursor:        datatypes.JSON([]byte(`{}`)), AllowlistRevision: 1,
			Status:      models.HistoryBackfillJobStatusPending,
			MaxAttempts: 10, NextAttemptAt: &now, CreatedAt: now, UpdatedAt: now,
		}
		if err := tx.Omit(clause.Associations).Create(&job).Error; err != nil {
			return err
		}
		if !includeAsset {
			return nil
		}
		return tx.Omit(clause.Associations).Create(&models.HistoryBackfillJobAsset{
			HistoryBackfillJobID: id, DepositWalletID: f.walletID,
			BlockchainID: f.blockchainID, ChainAssetID: f.assetID,
			AllowlistRevision: 1,
		}).Error
	})
	if includeAsset && err != nil {
		t.Fatalf("insert canonical history job: %v", err)
	}
	if !includeAsset && (err == nil || !strings.Contains(err.Error(), "no immutable asset snapshot")) {
		t.Fatalf("history job without assets error = %v", err)
	}
	return id
}

func TestCanonicalHistoryJobOwnershipAndImmutableAssetSnapshot(t *testing.T) {
	t.Parallel()
	fixture := newCanonicalIngestFixture(t)
	jobID := fixture.insertHistoryJob(t, "evm_txlist", true)

	var job models.HistoryBackfillJob
	if err := fixture.db.First(&job, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	if job.DepositWalletID == nil || *job.DepositWalletID != fixture.walletID ||
		job.DeliveryCount != 0 || job.AttemptCount != 0 {
		t.Fatalf("canonical history job = %#v", job)
	}

	// With its asset snapshot, so only the boundary is missing.
	unbounded := job
	unbounded.ID = uuid.New()
	unbounded.Stream = "unbounded"
	unbounded.FrozenUpperBoundary, unbounded.BoundaryCapturedAt = nil, nil
	unbounded.CreatedAt, unbounded.UpdatedAt = time.Time{}, time.Time{}
	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Omit(clause.Associations).Create(&unbounded).Error; err != nil {
			return err
		}
		return tx.Omit(clause.Associations).Create(&models.HistoryBackfillJobAsset{
			HistoryBackfillJobID: unbounded.ID, DepositWalletID: fixture.walletID,
			BlockchainID: fixture.blockchainID, ChainAssetID: fixture.assetID, AllowlistRevision: 1,
		}).Error
	})
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || refused.Code != "23502" || refused.ColumnName != "frozen_upper_boundary" {
		t.Fatalf("a history job without its frozen boundary: %v, want the NOT NULL of frozen_upper_boundary", err)
	}

	if err := fixture.db.Model(&models.HistoryBackfillJob{}).
		Where("id = ?", jobID).Update("deposit_wallet_id", uuid.New()).Error; err == nil ||
		!strings.Contains(err.Error(), "immutable") {
		t.Fatalf("history ownership mutation error = %v", err)
	}
	if err := fixture.db.Model(&models.HistoryBackfillJobAsset{}).
		Where("history_backfill_job_id = ?", jobID).
		Update("allowlist_revision", 2).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("history asset mutation error = %v", err)
	}

	fixture.insertHistoryJob(t, "evm_txlistinternal", false)
}

func TestCanonicalCheckpointHeadsAndHealthConstraints(t *testing.T) {
	t.Parallel()
	fixture := newCanonicalIngestFixture(t)
	now := time.Now().UTC()
	if err := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("id = ?", fixture.checkpointID).Updates(map[string]any{
		"observed_position": 120, "observed_hash": "0xobserved",
		"safe_position": 118, "safe_hash": "0xsafe",
		"finalized_position": 115, "finalized_hash": "0xfinalized",
		"node_heads_observed_at": now, "last_successful_scan_at": now,
		"scanner_stale": false, "scanner_lag": 20,
	}).Error; err != nil {
		t.Fatalf("persist verified scanner heads: %v", err)
	}
	err := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("id = ?", fixture.checkpointID).
		Update("safe_position", 121).Error
	if err == nil {
		t.Fatal("safe head ahead of observed head unexpectedly succeeded")
	}
	// The update above satisfies every other clause, so only safe_position <= observed_position can fail.
	if got := postgresConstraint(err); got != "ck_chain_sync_checkpoints_heads" {
		t.Fatalf("safe-ahead-of-observed was refused by %q, want ck_chain_sync_checkpoints_heads: %v", got, err)
	}
	if err := fixture.db.Model(&models.ChainSyncCheckpoint{}).
		Where("id = ?", fixture.checkpointID).Updates(map[string]any{
		"halted_at": now, "halt_reason": "reorg_depth_exceeded", "scanner_stale": true,
	}).Error; err != nil {
		t.Fatalf("persist scanner halt: %v", err)
	}
}

func TestCanonicalObservationAndConflictEvidenceAreFenced(t *testing.T) {
	t.Parallel()
	fixture := newCanonicalIngestFixture(t)
	event := models.ChainEvent{
		ID: uuid.New(), BlockchainID: fixture.blockchainID,
		BlockPosition: int64Ptr(100), BlockHash: stringPtr("0xblock100"),
		EventKey: "evm:0xabc:native:root", TxID: "0xabc", EventKind: "native_transfer",
		Source: models.ChainEventSourceIndexer, Status: models.ChainEventStatusObserved,
		Finality: models.ChainFinalityProvisional, AllowlistRevision: 1,
		Metadata: datatypes.JSON([]byte(`{}`)),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&event).Error; err != nil {
		t.Fatalf("seed canonical event: %v", err)
	}
	digest := sha256.Sum256([]byte("canonical-event-content"))
	observation := models.ChainEventObservation{
		ID: uuid.New(), BlockchainID: fixture.blockchainID, ChainEventID: event.ID,
		Source: models.ChainEventSourceIndexer, Provider: "etherscan_v2",
		ObservationKey: "evm_txlist:0xblock100", BlockPosition: 100, BlockHash: "0xblock100",
		ContentHash: digest[:], Metadata: datatypes.JSON([]byte(`{"page":1}`)),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&observation).Error; err != nil {
		t.Fatalf("insert event observation: %v", err)
	}
	otherDigest := sha256.Sum256([]byte("different-content"))
	if err := fixture.db.Model(&models.ChainEventObservation{}).
		Where("id = ?", observation.ID).Update("content_hash", otherDigest[:]).Error; err == nil ||
		!strings.Contains(err.Error(), "immutable") {
		t.Fatalf("observation content mutation error = %v", err)
	}

	invalidConflict := models.ChainIngestConflict{
		ID: uuid.New(), BlockchainID: fixture.blockchainID, EventKey: event.EventKey,
		IncumbentSource: models.ChainEventSourceIndexer, ObservedSource: models.ChainEventSourceNode,
		IncumbentContentHash: digest[:], ObservedContentHash: digest[:],
		Status: models.ChainIngestConflictStatusOpen, Details: datatypes.JSON([]byte(`{}`)),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&invalidConflict).Error; err == nil {
		t.Fatal("conflict with identical digests unexpectedly succeeded")
	} else if got := postgresConstraint(err); got != "chain_ingest_conflicts_check1" {
		t.Fatalf("identical-digest conflict was refused by %q, want chain_ingest_conflicts_check1: %v", got, err)
	}
	conflict := invalidConflict
	conflict.ID = uuid.New()
	conflict.ObservedContentHash = otherDigest[:]
	if err := fixture.db.Omit(clause.Associations).Create(&conflict).Error; err != nil {
		t.Fatalf("insert ingest conflict: %v", err)
	}
	resolvedAt := time.Now().UTC()
	if err := fixture.db.Model(&models.ChainIngestConflict{}).
		Where("id = ?", conflict.ID).Updates(map[string]any{
		"status": "resolved", "resolved_at": resolvedAt,
		"resolved_by": "operator:test", "resolution": "node evidence accepted",
	}).Error; err != nil {
		t.Fatalf("resolve ingest conflict: %v", err)
	}
	if err := fixture.db.Model(&models.ChainIngestConflict{}).
		Where("id = ?", conflict.ID).Update("resolution", "changed").Error; err == nil ||
		!strings.Contains(err.Error(), "immutable") {
		t.Fatalf("resolved conflict mutation error = %v", err)
	}

	if bytes.Equal(digest[:], otherDigest[:]) {
		t.Fatal("test digests unexpectedly equal")
	}
}

func int64Ptr(value int64) *int64 { return &value }
