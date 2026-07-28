package models

import (
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

type ProjectAssetAccountStatus string

const (
	ProjectAssetAccountStatusActive ProjectAssetAccountStatus = "active"
	ProjectAssetAccountStatusFrozen ProjectAssetAccountStatus = "frozen"
	ProjectAssetAccountStatusClosed ProjectAssetAccountStatus = "closed"
)

func (s ProjectAssetAccountStatus) Valid() bool {
	return s == ProjectAssetAccountStatusActive || s == ProjectAssetAccountStatusFrozen ||
		s == ProjectAssetAccountStatusClosed
}

func (s ProjectAssetAccountStatus) Terminal() bool {
	return s == ProjectAssetAccountStatusClosed
}

type ProjectAssetPostingDirection string

const (
	ProjectAssetPostingDirectionCredit ProjectAssetPostingDirection = "credit"
	ProjectAssetPostingDirectionDebit  ProjectAssetPostingDirection = "debit"
)

func (d ProjectAssetPostingDirection) Valid() bool {
	return d == ProjectAssetPostingDirectionCredit || d == ProjectAssetPostingDirectionDebit
}

type ProjectAssetPostingRole string

const (
	ProjectAssetPostingRoleChainEffect ProjectAssetPostingRole = "chain_effect"
	ProjectAssetPostingRolePrincipal   ProjectAssetPostingRole = "principal"
	ProjectAssetPostingRoleNetworkFee  ProjectAssetPostingRole = "network_fee"
	ProjectAssetPostingRoleRent        ProjectAssetPostingRole = "rent"
	ProjectAssetPostingRoleIssuerFee   ProjectAssetPostingRole = "issuer_fee"
	ProjectAssetPostingRoleAdjustment  ProjectAssetPostingRole = "adjustment"
	ProjectAssetPostingRoleReversal    ProjectAssetPostingRole = "reversal"
)

func (r ProjectAssetPostingRole) Valid() bool {
	switch r {
	case ProjectAssetPostingRoleChainEffect,
		ProjectAssetPostingRolePrincipal,
		ProjectAssetPostingRoleNetworkFee,
		ProjectAssetPostingRoleRent,
		ProjectAssetPostingRoleIssuerFee,
		ProjectAssetPostingRoleAdjustment,
		ProjectAssetPostingRoleReversal:
		return true
	default:
		return false
	}
}

type ProjectAssetPostingSource string

const (
	ProjectAssetPostingSourceChainEffect          ProjectAssetPostingSource = "chain_effect"
	ProjectAssetPostingSourceWithdrawalSettlement ProjectAssetPostingSource = "withdrawal_settlement"
	ProjectAssetPostingSourceOperatorAdjustment   ProjectAssetPostingSource = "operator_adjustment"
	ProjectAssetPostingSourceReversal             ProjectAssetPostingSource = "reversal"
)

func (s ProjectAssetPostingSource) Valid() bool {
	return s == ProjectAssetPostingSourceChainEffect ||
		s == ProjectAssetPostingSourceWithdrawalSettlement ||
		s == ProjectAssetPostingSourceOperatorAdjustment ||
		s == ProjectAssetPostingSourceReversal
}

type WithdrawalReservationPurpose string

const (
	WithdrawalReservationPurposePrincipal  WithdrawalReservationPurpose = "principal"
	WithdrawalReservationPurposeNetworkFee WithdrawalReservationPurpose = "network_fee"
	// WithdrawalReservationPurposeAccountRent is migration 59's third hold: the
	// lamports an SPL payment funds a fresh destination token account with.
	WithdrawalReservationPurposeAccountRent WithdrawalReservationPurpose = "account_rent"
)

func (p WithdrawalReservationPurpose) Valid() bool {
	return p == WithdrawalReservationPurposePrincipal ||
		p == WithdrawalReservationPurposeNetworkFee ||
		p == WithdrawalReservationPurposeAccountRent
}

type WithdrawalReservationStatus string

const (
	WithdrawalReservationStatusActive   WithdrawalReservationStatus = "active"
	WithdrawalReservationStatusConsumed WithdrawalReservationStatus = "consumed"
	WithdrawalReservationStatusReleased WithdrawalReservationStatus = "released"
)

func (s WithdrawalReservationStatus) Valid() bool {
	return s == WithdrawalReservationStatusActive || s == WithdrawalReservationStatusConsumed ||
		s == WithdrawalReservationStatusReleased
}

func (s WithdrawalReservationStatus) Terminal() bool {
	return s == WithdrawalReservationStatusConsumed || s == WithdrawalReservationStatusReleased
}

type EVMNonceAllocationStatus string

const (
	EVMNonceAllocationStatusAllocated              EVMNonceAllocationStatus = "allocated"
	EVMNonceAllocationStatusSigned                 EVMNonceAllocationStatus = "signed"
	EVMNonceAllocationStatusBroadcast              EVMNonceAllocationStatus = "broadcast"
	EVMNonceAllocationStatusReconciliationRequired EVMNonceAllocationStatus = "reconciliation_required"
	EVMNonceAllocationStatusConfirmed              EVMNonceAllocationStatus = "confirmed"
	EVMNonceAllocationStatusReplaced               EVMNonceAllocationStatus = "replaced"
)

func (s EVMNonceAllocationStatus) Valid() bool {
	switch s {
	case EVMNonceAllocationStatusAllocated,
		EVMNonceAllocationStatusSigned,
		EVMNonceAllocationStatusBroadcast,
		EVMNonceAllocationStatusReconciliationRequired,
		EVMNonceAllocationStatusConfirmed,
		EVMNonceAllocationStatusReplaced:
		return true
	default:
		return false
	}
}

func (s EVMNonceAllocationStatus) Terminal() bool {
	return s == EVMNonceAllocationStatusConfirmed || s == EVMNonceAllocationStatusReplaced
}

type OutboundProtocol string

const (
	OutboundProtocolEVM     OutboundProtocol = "evm"
	OutboundProtocolTron    OutboundProtocol = "tron"
	OutboundProtocolSolana  OutboundProtocol = "solana"
	OutboundProtocolXRPL    OutboundProtocol = "xrpl"
	OutboundProtocolBitcoin OutboundProtocol = "bitcoin"
)

func (p OutboundProtocol) Valid() bool {
	return p == OutboundProtocolEVM || p == OutboundProtocolTron ||
		p == OutboundProtocolSolana || p == OutboundProtocolXRPL ||
		p == OutboundProtocolBitcoin
}

type OutboundBroadcastAttemptStatus string

const (
	OutboundBroadcastAttemptStatusStarted   OutboundBroadcastAttemptStatus = "started"
	OutboundBroadcastAttemptStatusAccepted  OutboundBroadcastAttemptStatus = "accepted"
	OutboundBroadcastAttemptStatusRejected  OutboundBroadcastAttemptStatus = "rejected"
	OutboundBroadcastAttemptStatusAmbiguous OutboundBroadcastAttemptStatus = "ambiguous"
)

func (s OutboundBroadcastAttemptStatus) Valid() bool {
	return s == OutboundBroadcastAttemptStatusStarted || s == OutboundBroadcastAttemptStatusAccepted ||
		s == OutboundBroadcastAttemptStatusRejected || s == OutboundBroadcastAttemptStatusAmbiguous
}

func (s OutboundBroadcastAttemptStatus) Terminal() bool {
	return s == OutboundBroadcastAttemptStatusAccepted || s == OutboundBroadcastAttemptStatusRejected ||
		s == OutboundBroadcastAttemptStatusAmbiguous
}

type OutboundReconciliationStatus string

const (
	OutboundReconciliationStatusPending           OutboundReconciliationStatus = "pending"
	OutboundReconciliationStatusRunning           OutboundReconciliationStatus = "running"
	OutboundReconciliationStatusRetry             OutboundReconciliationStatus = "retry"
	OutboundReconciliationStatusOperatorAttention OutboundReconciliationStatus = "operator_attention"
	OutboundReconciliationStatusResolved          OutboundReconciliationStatus = "resolved"
	OutboundReconciliationStatusCancelled         OutboundReconciliationStatus = "cancelled"
)

func (s OutboundReconciliationStatus) Valid() bool {
	switch s {
	case OutboundReconciliationStatusPending,
		OutboundReconciliationStatusRunning,
		OutboundReconciliationStatusRetry,
		OutboundReconciliationStatusOperatorAttention,
		OutboundReconciliationStatusResolved,
		OutboundReconciliationStatusCancelled:
		return true
	default:
		return false
	}
}

func (s OutboundReconciliationStatus) Terminal() bool {
	return s == OutboundReconciliationStatusResolved || s == OutboundReconciliationStatusCancelled
}

// ProjectAssetAccount is an immutable project/network/asset identity. Its
// confirmed and spendable balances are derived from postings and active holds.
type ProjectAssetAccount struct {
	ID               uuid.UUID `gorm:"type:uuid;primaryKey"`
	ProjectID        uuid.UUID `gorm:"type:uuid"`
	BlockchainID     uuid.UUID `gorm:"type:uuid"`
	ChainAssetID     uuid.UUID `gorm:"type:uuid"`
	Status           ProjectAssetAccountStatus
	LockVersion      int64
	StatusReasonCode *string
	Metadata         datatypes.JSON `gorm:"type:jsonb;not null"`
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

func (ProjectAssetAccount) TableName() string { return "project_asset_accounts" }

// ProjectAssetPosting is immutable confirmed accounting provenance. Amount is
// a positive exact magnitude and Direction carries its sign.
type ProjectAssetPosting struct {
	ID                    uuid.UUID `gorm:"type:uuid;primaryKey"`
	ProjectAssetAccountID uuid.UUID `gorm:"type:uuid"`
	ProjectID             uuid.UUID `gorm:"type:uuid"`
	BlockchainID          uuid.UUID `gorm:"type:uuid"`
	ChainAssetID          uuid.UUID `gorm:"type:uuid"`
	Direction             ProjectAssetPostingDirection
	Amount                ledger.ExactAmount `gorm:"type:numeric;not null"`
	RawAmount             string
	Role                  ProjectAssetPostingRole
	SourceType            ProjectAssetPostingSource
	ChainEffectID         *uuid.UUID
	WithdrawalID          *uuid.UUID
	AuditEventID          *uuid.UUID
	ReversesPostingID     *uuid.UUID
	Description           *string
	CreatedBy             string
	EffectiveAt           time.Time
	CreatedAt             time.Time
}

func (ProjectAssetPosting) TableName() string { return "project_asset_postings" }

type WithdrawalReservation struct {
	ID                     uuid.UUID `gorm:"type:uuid;primaryKey"`
	WithdrawalID           uuid.UUID `gorm:"type:uuid"`
	ProjectAssetAccountID  uuid.UUID `gorm:"type:uuid"`
	ProjectID              uuid.UUID `gorm:"type:uuid"`
	BlockchainID           uuid.UUID `gorm:"type:uuid"`
	ChainAssetID           uuid.UUID `gorm:"type:uuid"`
	Purpose                WithdrawalReservationPurpose
	Generation             int64
	Amount                 ledger.ExactAmount `gorm:"type:numeric;not null"`
	RawAmount              string
	Status                 WithdrawalReservationStatus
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

// SignedTransactionIntent contains immutable wire bytes and deterministic
// protocol identity. Never include SignedTransactionBytes in logs or API DTOs.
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

// OutboundWithdrawalLease maps only the lease/fence columns needed by a
// canonical worker, without changing the compatibility Withdrawal model.
type OutboundWithdrawalLease struct {
	ID                uuid.UUID `gorm:"type:uuid;primaryKey"`
	Status            WithdrawalStatus
	LeaseOwner        *string
	LeaseAcquiredAt   *time.Time
	LeaseExpiresAt    *time.Time
	LeaseFencingToken int64
	UpdatedAt         time.Time
}

func (OutboundWithdrawalLease) TableName() string { return "withdrawals" }
