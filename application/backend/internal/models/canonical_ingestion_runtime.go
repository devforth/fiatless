package models

import "github.com/google/uuid"

// Immutable snapshot, so a retry cannot reinterpret a different asset definition; the job holds the revision.
type HistoryBackfillJobAsset struct {
	HistoryBackfillJobID uuid.UUID `gorm:"type:uuid;primaryKey"`
	DepositWalletID      uuid.UUID `gorm:"type:uuid"`
	BlockchainID         uuid.UUID `gorm:"type:uuid"`
	ChainAssetID         uuid.UUID `gorm:"type:uuid;primaryKey"`
}
