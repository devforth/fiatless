package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

type HistoryBackfillJobStatus string

const (
	HistoryBackfillJobStatusPending   HistoryBackfillJobStatus = "pending"
	HistoryBackfillJobStatusRunning   HistoryBackfillJobStatus = "running"
	HistoryBackfillJobStatusCompleted HistoryBackfillJobStatus = "completed"
	HistoryBackfillJobStatusFailed    HistoryBackfillJobStatus = "failed"
	HistoryBackfillJobStatusCancelled HistoryBackfillJobStatus = "cancelled"
)

type AuditActorType string

const (
	AuditActorTypeAdminUser AuditActorType = "admin_user"
	AuditActorTypeSystem    AuditActorType = "system"
	AuditActorTypeWorker    AuditActorType = "worker"
)

// OpaqueCursor belongs to the provider adapter; never interpret it here.
type HistoryBackfillJob struct {
	ID                  uuid.UUID  `gorm:"type:uuid;primaryKey"`
	WalletID            uuid.UUID  `gorm:"type:uuid"`
	BlockchainID        uuid.UUID  `gorm:"type:uuid"`
	DepositWalletID     *uuid.UUID `gorm:"type:uuid"`
	Provider            string
	Stream              string
	Generation          int64          `gorm:"default:1"`
	FrozenUpperBoundary datatypes.JSON `gorm:"type:jsonb"`
	OpaqueCursor        datatypes.JSON `gorm:"type:jsonb;not null"`
	AllowlistRevision   int64
	Status              HistoryBackfillJobStatus `gorm:"type:text;default:pending"`
	AttemptCount        int
	DeliveryCount       int64
	MaxAttempts         int        `gorm:"default:10"`
	NextAttemptAt       *time.Time `gorm:"default:CURRENT_TIMESTAMP"`
	LeaseOwner          *string
	LeaseAcquiredAt     *time.Time
	LeaseExpiresAt      *time.Time
	LastError           *string
	LastErrorAt         *time.Time
	CompletedAt         *time.Time
	CreatedAt           time.Time
}

type OutboxEvent struct {
	ID               uuid.UUID `gorm:"type:uuid;primaryKey"`
	DeduplicationKey string
	EventType        string
	AggregateType    string
	AggregateID      string
	Payload          datatypes.JSON `gorm:"type:jsonb;not null"`
	OccurredAt       time.Time
	PublishedAt      *time.Time
	CreatedAt        time.Time
}

// Append-only; state and metadata must be redacted and hold no secrets.
type AuditEvent struct {
	ID          uuid.UUID      `gorm:"type:uuid;primaryKey"`
	ActorType   AuditActorType `gorm:"type:text"`
	ActorID     string
	Action      string
	TargetType  string
	TargetID    string
	RequestID   *string
	SourceIP    *string `gorm:"type:inet"`
	UserAgent   *string
	BeforeState datatypes.JSON `gorm:"type:jsonb"`
	AfterState  datatypes.JSON `gorm:"type:jsonb"`
	Metadata    datatypes.JSON `gorm:"type:jsonb;not null"`
	OccurredAt  time.Time
	CreatedAt   time.Time
}
