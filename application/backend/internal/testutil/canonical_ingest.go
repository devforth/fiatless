package testutil

import (
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type CanonicalIngestFixture struct {
	DB           *gorm.DB
	BlockchainID uuid.UUID
	AssetID      uuid.UUID
	WalletID     uuid.UUID
	CheckpointID uuid.UUID
}

func NewCanonicalIngestFixture(t *testing.T) CanonicalIngestFixture {
	t.Helper()
	db := NewPostgresDB(t)
	decimals := 18
	asset := SeedExternalAssetFixture(t, db, "ethereum", &decimals, ledger.AmountModelAtomicInteger)
	walletID := uuid.New()
	metaID := uuid.New()
	SeedCustodyRoot(t, db, metaID, asset.NetworkID, "0x"+strings.Repeat("11", 20))
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: "0x" + strings.Repeat("22", 20), MetaID: metaID,
		DerivationIndex: 1, DerivationPath: "m/44'/60'/0'/0/1",
	}).Error; err != nil {
		t.Fatalf("seed canonical history wallet: %v", err)
	}
	now := time.Now().UTC()
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: walletID, BlockchainID: asset.NetworkID,
		WalletID: &walletID, ExternalID: "canonical-ingest-" + walletID.String(),
		ActualAddressType: new("evm_hex"),
		Address:           new("0x" + strings.Repeat("22", 20)),
		Status:            models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		RequestedBy:       "canonical-ingest-test",
		CreatedAt:         now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed active deposit wallet: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: asset.NetworkID,
		ChainAssetID: asset.AssetID,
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
	return CanonicalIngestFixture{
		DB: db, BlockchainID: asset.NetworkID,
		AssetID: asset.AssetID, WalletID: walletID, CheckpointID: checkpointID,
	}
}

func (f CanonicalIngestFixture) InsertHistoryJob(t *testing.T, stream string, includeAsset bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	now := time.Now().UTC()
	err := f.DB.Transaction(func(tx *gorm.DB) error {
		job := models.HistoryBackfillJob{
			ID: id, WalletID: f.WalletID,
			BlockchainID:    f.BlockchainID,
			DepositWalletID: &f.WalletID,
			Provider:        "etherscan_v2", Stream: stream, Generation: 1,
			FrozenUpperBoundary: datatypes.JSON([]byte(`{"position":100,"block_hash":"0xblock100"}`)),
			OpaqueCursor:        datatypes.JSON([]byte(`{}`)), AllowlistRevision: 1,
			Status:      models.HistoryBackfillJobStatusPending,
			MaxAttempts: 10, NextAttemptAt: &now, CreatedAt: now,
		}
		if err := tx.Omit(clause.Associations).Create(&job).Error; err != nil {
			return err
		}
		if !includeAsset {
			return nil
		}
		return tx.Omit(clause.Associations).Create(&models.HistoryBackfillJobAsset{
			HistoryBackfillJobID: id, DepositWalletID: f.WalletID,
			BlockchainID: f.BlockchainID, ChainAssetID: f.AssetID,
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
