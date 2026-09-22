package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

type ProjectStatus string

const (
	ProjectStatusActive    ProjectStatus = "active"
	ProjectStatusSuspended ProjectStatus = "suspended"
)

type APIScope string

const (
	APIScopeWalletsWrite     APIScope = "wallets:write"
	APIScopeLedgerRead       APIScope = "ledger:read"
	APIScopeWithdrawalsWrite APIScope = "withdrawals:write"
	APIScopeWebhooksManage   APIScope = "webhooks:manage"
	APIScopeAdminSweep       APIScope = "admin:sweep"
	APIScopeAdminChains      APIScope = "admin:chains"
	APIScopeAdminMetrics     APIScope = "admin:metrics"
	APIScopeAdminAssets      APIScope = "admin:assets"
)

type IdempotencyStatus string

const (
	IdempotencyStatusProcessing IdempotencyStatus = "processing"
	IdempotencyStatusCompleted  IdempotencyStatus = "completed"
	IdempotencyStatusFailed     IdempotencyStatus = "failed"
)

type HistoryBackfillJobStatus string

const (
	HistoryBackfillJobStatusPending   HistoryBackfillJobStatus = "pending"
	HistoryBackfillJobStatusRunning   HistoryBackfillJobStatus = "running"
	HistoryBackfillJobStatusRetry     HistoryBackfillJobStatus = "retry"
	HistoryBackfillJobStatusCompleted HistoryBackfillJobStatus = "completed"
	HistoryBackfillJobStatusFailed    HistoryBackfillJobStatus = "failed"
	HistoryBackfillJobStatusDead      HistoryBackfillJobStatus = "dead"
	HistoryBackfillJobStatusCancelled HistoryBackfillJobStatus = "cancelled"
)

type AuditActorType string

const (
	AuditActorTypeAdminUser AuditActorType = "admin_user"
	AuditActorTypeSystem    AuditActorType = "system"
	AuditActorTypeWorker    AuditActorType = "worker"
)

type Project struct {
	ID        uuid.UUID      `gorm:"type:uuid;primaryKey"`
	Slug      string         `gorm:"type:varchar(100)"`
	Name      string         `gorm:"type:varchar(255)"`
	Status    ProjectStatus  `gorm:"type:varchar(16);default:active"`
	Metadata  datatypes.JSON `gorm:"type:jsonb;not null"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Both the in-flight command claim and its terminal replay snapshot.
type IdempotencyKey struct {
	ID                   uuid.UUID `gorm:"type:uuid;primaryKey"`
	Key                  string    `gorm:"column:idempotency_key;type:varchar(255)"`
	Operation            string    `gorm:"type:varchar(255)"`
	RequestHash          []byte    `gorm:"type:bytea;not null"`
	RequestHashAlgorithm string    `gorm:"type:varchar(32);default:sha256"`
	Status               IdempotencyStatus
	ResourceType         *string
	ResourceID           *uuid.UUID `gorm:"type:uuid"`
	ResponseStatus       *int
	ResponseHeaders      datatypes.JSON `gorm:"type:jsonb"`
	ResponseBody         datatypes.JSON `gorm:"type:jsonb"`
	CompletedAt          *time.Time
	ExpiresAt            time.Time
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// OpaqueCursor belongs to the provider adapter; never interpret it here.
type HistoryBackfillJob struct {
	ID                  uuid.UUID `gorm:"type:uuid;primaryKey"`
	WalletID            uuid.UUID `gorm:"type:uuid"`
	BlockchainID        uuid.UUID `gorm:"type:uuid"`
	JobProtocol         int16
	DepositWalletID     *uuid.UUID `gorm:"type:uuid"`
	Provider            string
	Stream              string
	Generation          int64          `gorm:"default:1"`
	FrozenUpperBoundary datatypes.JSON `gorm:"type:jsonb"`
	BoundaryCapturedAt  *time.Time
	OpaqueCursor        datatypes.JSON `gorm:"type:jsonb;not null"`
	AllowlistRevision   int64
	Status              HistoryBackfillJobStatus `gorm:"type:varchar(16);default:pending"`
	AttemptCount        int
	DeliveryCount       int64
	MaxAttempts         int        `gorm:"default:10"`
	NextAttemptAt       *time.Time `gorm:"default:CURRENT_TIMESTAMP"`
	LastAttemptAt       *time.Time
	LeaseOwner          *string
	LeaseAcquiredAt     *time.Time
	LeaseExpiresAt      *time.Time
	LastError           *string
	LastErrorAt         *time.Time
	CompletedAt         *time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type OutboxEvent struct {
	ID               uuid.UUID `gorm:"type:uuid;primaryKey"`
	DeduplicationKey string
	EventType        string
	AggregateType    string
	AggregateID      string
	SchemaVersion    int            `gorm:"default:1"`
	Payload          datatypes.JSON `gorm:"type:jsonb;not null"`
	OccurredAt       time.Time
	AvailableAt      time.Time
	LeaseOwner       *string
	LeaseAcquiredAt  *time.Time
	LeaseExpiresAt   *time.Time
	PublishedAt      *time.Time
	AttemptCount     int
	LastAttemptAt    *time.Time
	LastError        *string
	LastErrorAt      *time.Time
	CreatedAt        time.Time
}

// Append-only; state and metadata must be redacted and hold no secrets.
type AuditEvent struct {
	ID          uuid.UUID      `gorm:"type:uuid;primaryKey"`
	ActorType   AuditActorType `gorm:"type:varchar(32)"`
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
