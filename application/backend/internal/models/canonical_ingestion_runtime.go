package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

const HistoryBackfillJobProtocolCanonical int16 = 1

// HistoryBackfillJobAsset is the immutable asset/revision snapshot consumed by
// one provider stream. It prevents a retry from interpreting a different
// contract, mint, issuer, decimal definition, or allowlist revision.
type HistoryBackfillJobAsset struct {
	HistoryBackfillJobID uuid.UUID `gorm:"type:uuid;primaryKey"`
	DepositWalletID      uuid.UUID `gorm:"type:uuid"`
	BlockchainID         uuid.UUID `gorm:"type:uuid"`
	ChainAssetID         uuid.UUID `gorm:"type:uuid;primaryKey"`
	AllowlistRevision    int64
	CreatedAt            time.Time
}

// ChainEventObservation retains provenance after the source-independent
// ChainEvent row has converged. ContentHash is a SHA-256 digest of the
// canonical event/effect payload, not of raw provider JSON.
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

func (s ChainIngestConflictStatus) Valid() bool {
	return s == ChainIngestConflictStatusOpen ||
		s == ChainIngestConflictStatusResolved ||
		s == ChainIngestConflictStatusRejected
}

// ChainIngestConflict is durable operator work created when history and live
// normalize the same event key to different content. The page/block commit is
// rolled back and the relevant cursor remains unchanged.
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
