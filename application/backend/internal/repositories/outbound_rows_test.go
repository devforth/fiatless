package repositories_test

// GORM row types for the outbound and webhook-endpoint tables these tests seed
// and read back. Production code reaches these tables only through SQL in the
// stores, so the row models are test-only.

import (
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

type EVMNonceAllocationStatus string

const (
	EVMNonceAllocationStatusAllocated              EVMNonceAllocationStatus = "allocated"
	EVMNonceAllocationStatusSigned                 EVMNonceAllocationStatus = "signed"
	EVMNonceAllocationStatusBroadcast              EVMNonceAllocationStatus = "broadcast"
	EVMNonceAllocationStatusReconciliationRequired EVMNonceAllocationStatus = "reconciliation_required"
	EVMNonceAllocationStatusConfirmed              EVMNonceAllocationStatus = "confirmed"
	EVMNonceAllocationStatusReplaced               EVMNonceAllocationStatus = "replaced"
)

type OutboundProtocol string

const (
	OutboundProtocolEVM     OutboundProtocol = "evm"
	OutboundProtocolTron    OutboundProtocol = "tron"
	OutboundProtocolSolana  OutboundProtocol = "solana"
	OutboundProtocolXRPL    OutboundProtocol = "xrpl"
	OutboundProtocolBitcoin OutboundProtocol = "bitcoin"
)

type OutboundBroadcastAttemptStatus string

const (
	OutboundBroadcastAttemptStatusStarted   OutboundBroadcastAttemptStatus = "started"
	OutboundBroadcastAttemptStatusAccepted  OutboundBroadcastAttemptStatus = "accepted"
	OutboundBroadcastAttemptStatusRejected  OutboundBroadcastAttemptStatus = "rejected"
	OutboundBroadcastAttemptStatusAmbiguous OutboundBroadcastAttemptStatus = "ambiguous"
)

type OutboundReconciliationStatus string

const (
	OutboundReconciliationStatusPending           OutboundReconciliationStatus = "pending"
	OutboundReconciliationStatusRunning           OutboundReconciliationStatus = "running"
	OutboundReconciliationStatusRetry             OutboundReconciliationStatus = "retry"
	OutboundReconciliationStatusOperatorAttention OutboundReconciliationStatus = "operator_attention"
	OutboundReconciliationStatusResolved          OutboundReconciliationStatus = "resolved"
	OutboundReconciliationStatusCancelled         OutboundReconciliationStatus = "cancelled"
)

type WithdrawalReservation struct {
	ID                     uuid.UUID `gorm:"type:uuid;primaryKey"`
	WithdrawalID           uuid.UUID `gorm:"type:uuid"`
	ProjectAssetAccountID  uuid.UUID `gorm:"type:uuid"`
	ProjectID              uuid.UUID `gorm:"type:uuid"`
	BlockchainID           uuid.UUID `gorm:"type:uuid"`
	ChainAssetID           uuid.UUID `gorm:"type:uuid"`
	Purpose                models.WithdrawalReservationPurpose
	Generation             int64
	Amount                 ledger.ExactAmount `gorm:"type:numeric;not null"`
	RawAmount              string
	Status                 models.WithdrawalReservationStatus
	WithdrawalFencingToken int64
	ReservationToken       uuid.UUID `gorm:"type:uuid"`
	ReservedBy             string
	SettlementPostingID    *uuid.UUID
	ReleaseReasonCode      *string
	ReleasedBy             *string
	TerminalAt             *time.Time
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

func (WithdrawalReservation) TableName() string { return "withdrawal_reservations" }

type EVMAccountNonceState struct {
	ID                    uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID          uuid.UUID `gorm:"type:uuid"`
	Address               string
	NextNonce             ledger.ExactAmount `gorm:"type:numeric;not null"`
	ObservedPendingNonce  ledger.ExactAmount `gorm:"type:numeric;not null"`
	ObservedAt            time.Time
	ObservedBlockPosition *int64
	Version               int64
	Metadata              datatypes.JSON `gorm:"type:jsonb;not null"`
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

func (EVMAccountNonceState) TableName() string { return "evm_account_nonce_states" }

type EVMNonceAllocation struct {
	ID                     uuid.UUID `gorm:"type:uuid;primaryKey"`
	NonceStateID           uuid.UUID `gorm:"type:uuid"`
	BlockchainID           uuid.UUID `gorm:"type:uuid"`
	Address                string
	WithdrawalID           uuid.UUID `gorm:"type:uuid"`
	Generation             int64
	Nonce                  ledger.ExactAmount `gorm:"type:numeric;not null"`
	AllocationFencingToken int64
	WithdrawalFencingToken int64
	AllocatedBy            string
	Status                 EVMNonceAllocationStatus
	SignedAt               *time.Time
	BroadcastAt            *time.Time
	TerminalAt             *time.Time
	Metadata               datatypes.JSON `gorm:"type:jsonb;not null"`
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

func (EVMNonceAllocation) TableName() string { return "evm_nonce_allocations" }

type SignedTransactionIntent struct {
	ID                      uuid.UUID `gorm:"type:uuid;primaryKey"`
	WithdrawalID            uuid.UUID `gorm:"type:uuid"`
	ProjectID               uuid.UUID `gorm:"type:uuid"`
	BlockchainID            uuid.UUID `gorm:"type:uuid"`
	ChainAssetID            uuid.UUID `gorm:"type:uuid"`
	SigningGeneration       int64
	WithdrawalFencingToken  int64
	Protocol                OutboundProtocol
	ProtocolIdentity        datatypes.JSON `gorm:"type:jsonb;not null"`
	EVMNonceAllocationID    *uuid.UUID     `gorm:"column:evm_nonce_allocation_id"`
	TxHash                  string
	SignedTransactionBytes  []byte `gorm:"type:bytea;not null"`
	SignedTransactionSHA256 []byte `gorm:"column:signed_transaction_sha256;type:bytea;not null"`
	Serializer              string
	SignerKeyReference      string
	SignerKeyVersion        string
	SignedBy                string
	SignedAt                time.Time
	CreatedAt               time.Time
}

func (SignedTransactionIntent) TableName() string { return "signed_transaction_intents" }

type OutboundBroadcastAttempt struct {
	ID                         uuid.UUID `gorm:"type:uuid;primaryKey"`
	SignedTransactionIntentID  uuid.UUID `gorm:"type:uuid"`
	WithdrawalID               uuid.UUID `gorm:"type:uuid"`
	BlockchainID               uuid.UUID `gorm:"type:uuid"`
	AttemptNumber              int
	AttemptToken               uuid.UUID `gorm:"type:uuid"`
	WithdrawalFencingToken     int64
	ReconciliationCaseID       *uuid.UUID
	ReconciliationFencingToken *int64
	Provider                   string
	WorkerID                   string
	Status                     OutboundBroadcastAttemptStatus
	ProviderReference          *string
	SafeErrorCode              *string
	SafeContext                datatypes.JSON `gorm:"type:jsonb;not null"`
	StartedAt                  time.Time
	CompletedAt                *time.Time
	CreatedAt                  time.Time
	UpdatedAt                  time.Time
}

func (OutboundBroadcastAttempt) TableName() string { return "outbound_broadcast_attempts" }

type OutboundReconciliationCase struct {
	ID                        uuid.UUID `gorm:"type:uuid;primaryKey"`
	ProjectID                 uuid.UUID `gorm:"type:uuid"`
	BlockchainID              uuid.UUID `gorm:"type:uuid"`
	WithdrawalID              uuid.UUID `gorm:"type:uuid"`
	SignedTransactionIntentID uuid.UUID `gorm:"type:uuid"`
	BroadcastAttemptID        *uuid.UUID
	Generation                int64
	ReasonCode                string
	Status                    OutboundReconciliationStatus
	AttemptCount              int
	MaxAttempts               int
	NextAttemptAt             *time.Time
	LastAttemptAt             *time.Time
	LeaseOwner                *string
	LeaseAcquiredAt           *time.Time
	LeaseExpiresAt            *time.Time
	LeaseFencingToken         int64
	LastSafeErrorCode         *string
	LastErrorAt               *time.Time
	SafeContext               datatypes.JSON `gorm:"type:jsonb;not null"`
	AttentionReasonCode       *string
	AttentionRequestedAt      *time.Time
	ResolutionCode            *string
	ResolutionActorID         *string
	ResolutionAuditEventID    *uuid.UUID
	ResolvedAt                *time.Time
	CreatedBy                 string
	CreatedAt                 time.Time
	UpdatedAt                 time.Time
}

func (OutboundReconciliationCase) TableName() string { return "outbound_reconciliation_cases" }

// OutboundWithdrawalLease maps only the lease/fence columns of withdrawals.
type OutboundWithdrawalLease struct {
	ID                uuid.UUID `gorm:"type:uuid;primaryKey"`
	Status            models.WithdrawalStatus
	LeaseOwner        *string
	LeaseAcquiredAt   *time.Time
	LeaseExpiresAt    *time.Time
	LeaseFencingToken int64
	UpdatedAt         time.Time
}

func (OutboundWithdrawalLease) TableName() string { return "withdrawals" }

// WebhookEndpoint is one project-owned HTTPS destination.
type WebhookEndpoint struct {
	ID                 uuid.UUID                    `gorm:"type:uuid;primaryKey"`
	ProjectID          uuid.UUID                    `gorm:"type:uuid;not null"`
	URL                string                       `gorm:"column:url;not null"`
	Description        *string                      ``
	SecretVersion      int                          `gorm:"not null;default:1"`
	Status             models.WebhookEndpointStatus `gorm:"type:varchar(16);not null;default:active"`
	DisabledReasonCode *string                      ``
	CreatedBy          string                       `gorm:"not null"`
	CreatedAt          time.Time                    ``
	UpdatedAt          time.Time                    ``
}

func (WebhookEndpoint) TableName() string { return "webhook_endpoints" }

func eip155Fence(chainID int64) *int64 { return &chainID }
