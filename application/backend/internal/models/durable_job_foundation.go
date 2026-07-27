package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// ProjectStatus controls whether a tenant may authenticate. V1 provisions one
// project, but durable caller and idempotency records are project-scoped from
// their first write.
type ProjectStatus string

const (
	ProjectStatusActive    ProjectStatus = "active"
	ProjectStatusSuspended ProjectStatus = "suspended"
)

func (s ProjectStatus) Valid() bool {
	return s == ProjectStatusActive || s == ProjectStatusSuspended
}

// APIScope is a durable authorization capability stored in APIKey.Scopes.
// Money-moving and operator scopes are intentionally distinct from read-only
// access even while temporary route containment still exists.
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

func (s APIScope) Valid() bool {
	switch s {
	case APIScopeWalletsWrite,
		APIScopeLedgerRead,
		APIScopeWithdrawalsWrite,
		APIScopeWebhooksManage,
		APIScopeAdminSweep,
		APIScopeAdminChains,
		APIScopeAdminMetrics,
		APIScopeAdminAssets:
		return true
	default:
		return false
	}
}

type IdempotencyStatus string

const (
	IdempotencyStatusProcessing IdempotencyStatus = "processing"
	IdempotencyStatusCompleted  IdempotencyStatus = "completed"
	IdempotencyStatusFailed     IdempotencyStatus = "failed"
)

func (s IdempotencyStatus) Valid() bool {
	return s == IdempotencyStatusProcessing || s == IdempotencyStatusCompleted || s == IdempotencyStatusFailed
}

func (s IdempotencyStatus) Terminal() bool {
	return s == IdempotencyStatusCompleted || s == IdempotencyStatusFailed
}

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

func (s HistoryBackfillJobStatus) Valid() bool {
	switch s {
	case HistoryBackfillJobStatusPending,
		HistoryBackfillJobStatusRunning,
		HistoryBackfillJobStatusRetry,
		HistoryBackfillJobStatusCompleted,
		HistoryBackfillJobStatusFailed,
		HistoryBackfillJobStatusDead,
		HistoryBackfillJobStatusCancelled:
		return true
	default:
		return false
	}
}

func (s HistoryBackfillJobStatus) Terminal() bool {
	return s == HistoryBackfillJobStatusCompleted || s == HistoryBackfillJobStatusFailed ||
		s == HistoryBackfillJobStatusDead || s == HistoryBackfillJobStatusCancelled
}

type AssetActivationPhase string

const (
	AssetActivationPhaseBoundary    AssetActivationPhase = "boundary"
	AssetActivationPhaseCoverage    AssetActivationPhase = "coverage"
	AssetActivationPhaseLiveHandoff AssetActivationPhase = "live_handoff"
	AssetActivationPhaseComplete    AssetActivationPhase = "complete"
)

func (p AssetActivationPhase) Valid() bool {
	return p == AssetActivationPhaseBoundary || p == AssetActivationPhaseCoverage ||
		p == AssetActivationPhaseLiveHandoff || p == AssetActivationPhaseComplete
}

type AssetActivationJobStatus string

const (
	AssetActivationJobStatusPending   AssetActivationJobStatus = "pending"
	AssetActivationJobStatusRunning   AssetActivationJobStatus = "running"
	AssetActivationJobStatusRetry     AssetActivationJobStatus = "retry"
	AssetActivationJobStatusActive    AssetActivationJobStatus = "active"
	AssetActivationJobStatusFailed    AssetActivationJobStatus = "failed"
	AssetActivationJobStatusDead      AssetActivationJobStatus = "dead"
	AssetActivationJobStatusCancelled AssetActivationJobStatus = "cancelled"
)

func (s AssetActivationJobStatus) Valid() bool {
	switch s {
	case AssetActivationJobStatusPending,
		AssetActivationJobStatusRunning,
		AssetActivationJobStatusRetry,
		AssetActivationJobStatusActive,
		AssetActivationJobStatusFailed,
		AssetActivationJobStatusDead,
		AssetActivationJobStatusCancelled:
		return true
	default:
		return false
	}
}

func (s AssetActivationJobStatus) Terminal() bool {
	return s == AssetActivationJobStatusActive || s == AssetActivationJobStatusFailed ||
		s == AssetActivationJobStatusDead || s == AssetActivationJobStatusCancelled
}

type AuditActorType string

const (
	AuditActorTypeAPIKey    AuditActorType = "api_key"
	AuditActorTypeAdminUser AuditActorType = "admin_user"
	AuditActorTypeSystem    AuditActorType = "system"
	AuditActorTypeWorker    AuditActorType = "worker"
)

func (a AuditActorType) Valid() bool {
	return a == AuditActorTypeAPIKey || a == AuditActorTypeAdminUser ||
		a == AuditActorTypeSystem || a == AuditActorTypeWorker
}

type Project struct {
	ID        uuid.UUID      `gorm:"type:uuid;primaryKey"`
	Slug      string         `gorm:"type:varchar(100)"`
	Name      string         `gorm:"type:varchar(255)"`
	Status    ProjectStatus  `gorm:"type:varchar(16);default:active"`
	Metadata  datatypes.JSON `gorm:"type:jsonb;not null"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

// APIKey contains only a non-secret prefix and one-way digest. KeyHash and its
// identity fields are immutable in PostgreSQL; rotation creates a new row.
type APIKey struct {
	ID               uuid.UUID      `gorm:"type:uuid;primaryKey"`
	ProjectID        uuid.UUID      `gorm:"type:uuid"`
	Name             string         `gorm:"type:varchar(255)"`
	KeyPrefix        string         `gorm:"type:varchar(32)"`
	KeyHash          []byte         `gorm:"type:bytea;not null"`
	HashAlgorithm    string         `gorm:"type:varchar(32)"`
	Scopes           datatypes.JSON `gorm:"type:jsonb;not null"`
	Metadata         datatypes.JSON `gorm:"type:jsonb;not null"`
	ExpiresAt        *time.Time
	RevokedAt        *time.Time
	RevokedBy        *string
	RevocationReason *string
	LastUsedAt       *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// IdempotencyKey is both the in-flight command claim and its terminal replay
// snapshot. Response JSON remains string-safe for exact monetary values.
type IdempotencyKey struct {
	ID                   uuid.UUID `gorm:"type:uuid;primaryKey"`
	ProjectID            uuid.UUID `gorm:"type:uuid"`
	APIKeyID             *uuid.UUID
	Key                  string `gorm:"column:idempotency_key;type:varchar(255)"`
	Operation            string `gorm:"type:varchar(255)"`
	RequestHash          []byte `gorm:"type:bytea;not null"`
	RequestHashAlgorithm string `gorm:"type:varchar(32);default:sha256"`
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

// HistoryBackfillJob covers exactly one wallet/provider/stream generation.
// OpaqueCursor belongs to the provider adapter and must be persisted without a
// shared-schema interpretation.
type HistoryBackfillJob struct {
	ID                  uuid.UUID `gorm:"type:uuid;primaryKey"`
	ProjectID           uuid.UUID `gorm:"type:uuid"`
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

// AssetActivationJob proves bounded existing-wallet coverage and an exact live
// checkpoint handoff before an allowlisted asset becomes active.
type AssetActivationJob struct {
	ID                      uuid.UUID `gorm:"type:uuid;primaryKey"`
	ProjectID               uuid.UUID `gorm:"type:uuid"`
	BlockchainID            uuid.UUID `gorm:"type:uuid"`
	ChainAssetID            uuid.UUID `gorm:"type:uuid"`
	AllowlistRevision       int64
	FrozenUpperBoundary     datatypes.JSON `gorm:"type:jsonb"`
	BoundaryCapturedAt      *time.Time
	CoverageTotal           *int64
	CoverageCompleted       int64
	CoverageCursor          datatypes.JSON `gorm:"type:jsonb;not null"`
	CoverageCompletedAt     *time.Time
	LiveHandoffCheckpointID *uuid.UUID `gorm:"type:uuid"`
	LiveHandoffPosition     *int64
	LiveHandoffCompletedAt  *time.Time
	Phase                   AssetActivationPhase     `gorm:"type:varchar(24);default:boundary"`
	Status                  AssetActivationJobStatus `gorm:"type:varchar(16);default:pending"`
	AttemptCount            int
	MaxAttempts             int        `gorm:"default:10"`
	NextAttemptAt           *time.Time `gorm:"default:CURRENT_TIMESTAMP"`
	LastAttemptAt           *time.Time
	LeaseOwner              *string
	LeaseAcquiredAt         *time.Time
	LeaseExpiresAt          *time.Time
	LastError               *string
	LastErrorAt             *time.Time
	CompletedAt             *time.Time
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// OutboxEvent is immutable domain data plus mutable delivery bookkeeping. A
// globally unique DeduplicationKey makes repeated transactional emission safe.
type OutboxEvent struct {
	ID               uuid.UUID `gorm:"type:uuid;primaryKey"`
	ProjectID        *uuid.UUID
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

// AuditEvent is append-only. State and metadata fields must contain redacted,
// non-secret objects safe for operators to inspect.
type AuditEvent struct {
	ID          uuid.UUID `gorm:"type:uuid;primaryKey"`
	ProjectID   *uuid.UUID
	APIKeyID    *uuid.UUID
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
