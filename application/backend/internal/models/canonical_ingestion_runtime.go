package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

const HistoryBackfillJobProtocolCanonical int16 = 1

// Immutable snapshot, so a retry cannot reinterpret a different asset definition or revision.
type HistoryBackfillJobAsset struct {
	HistoryBackfillJobID uuid.UUID `gorm:"type:uuid;primaryKey"`
	DepositWalletID      uuid.UUID `gorm:"type:uuid"`
	BlockchainID         uuid.UUID `gorm:"type:uuid"`
	ChainAssetID         uuid.UUID `gorm:"type:uuid;primaryKey"`
	AllowlistRevision    int64
	CreatedAt            time.Time
}

// ContentHash digests the canonical event/effect payload, never the raw provider JSON.
type ChainEventObservation struct {
	ID              uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID    uuid.UUID `gorm:"type:uuid"`
	ChainEventID    uuid.UUID `gorm:"type:uuid"`
	Source          ChainEventSource
	Provider        string
	ObservationKey  string
	BlockPosition   int64
	BlockHash       string
	ContentHash     []byte         `gorm:"type:bytea;not null"`
	Metadata        datatypes.JSON `gorm:"type:jsonb;not null"`
	FirstObservedAt time.Time
	LastObservedAt  time.Time
}

type ChainIngestConflictStatus string

const (
	ChainIngestConflictStatusOpen     ChainIngestConflictStatus = "open"
	ChainIngestConflictStatusResolved ChainIngestConflictStatus = "resolved"
	ChainIngestConflictStatusRejected ChainIngestConflictStatus = "rejected"
)

// History and live disagree on one event key; the commit is rolled back and the cursor stays put.
type ChainIngestConflict struct {
	ID                   uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID         uuid.UUID `gorm:"type:uuid"`
	EventKey             string
	IncumbentSource      ChainEventSource
	ObservedSource       ChainEventSource
	IncumbentContentHash []byte `gorm:"type:bytea;not null"`
	ObservedContentHash  []byte `gorm:"type:bytea;not null"`
	Status               ChainIngestConflictStatus
	Details              datatypes.JSON `gorm:"type:jsonb;not null"`
	DetectedAt           time.Time
	ResolvedAt           *time.Time
	ResolvedBy           *string
	Resolution           *string
}
