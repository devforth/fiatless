package models

import (
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// ChainAssetLifecycleState is the externally visible validation/activation
// state of a canonical asset deployment. Capabilities may be enabled only in
// the active state; PostgreSQL enforces that invariant as well.
type ChainAssetLifecycleState string

const (
	ChainAssetStatePendingValidation ChainAssetLifecycleState = "pending_validation"
	ChainAssetStatePendingBackfill   ChainAssetLifecycleState = "pending_backfill"
	ChainAssetStateActive            ChainAssetLifecycleState = "active"
	ChainAssetStateQuarantined       ChainAssetLifecycleState = "quarantined"
	ChainAssetStateRejected          ChainAssetLifecycleState = "rejected"
)

func (s ChainAssetLifecycleState) Valid() bool {
	switch s {
	case ChainAssetStatePendingValidation,
		ChainAssetStatePendingBackfill,
		ChainAssetStateActive,
		ChainAssetStateQuarantined,
		ChainAssetStateRejected:
		return true
	default:
		return false
	}
}

type DepositWalletStatus string

const (
	DepositWalletStatusQueued     DepositWalletStatus = "queued"
	DepositWalletStatusAllocating DepositWalletStatus = "allocating"
	DepositWalletStatusActive     DepositWalletStatus = "active"
	DepositWalletStatusFailed     DepositWalletStatus = "failed"
)

func (s DepositWalletStatus) Valid() bool {
	return s == DepositWalletStatusQueued || s == DepositWalletStatusAllocating ||
		s == DepositWalletStatusActive || s == DepositWalletStatusFailed
}

func (s DepositWalletStatus) Terminal() bool {
	return s == DepositWalletStatusActive || s == DepositWalletStatusFailed
}

type DepositHistorySyncStatus string

const (
	DepositHistorySyncStatusPending   DepositHistorySyncStatus = "pending"
	DepositHistorySyncStatusRunning   DepositHistorySyncStatus = "running"
	DepositHistorySyncStatusCompleted DepositHistorySyncStatus = "completed"
	DepositHistorySyncStatusFailed    DepositHistorySyncStatus = "failed"
)

func (s DepositHistorySyncStatus) Valid() bool {
	return s == DepositHistorySyncStatusPending || s == DepositHistorySyncStatusRunning ||
		s == DepositHistorySyncStatusCompleted || s == DepositHistorySyncStatusFailed
}

type WithdrawalStatus string

const (
	WithdrawalStatusQueued     WithdrawalStatus = "queued"
	WithdrawalStatusSigning    WithdrawalStatus = "signing"
	WithdrawalStatusBroadcast  WithdrawalStatus = "broadcast"
	WithdrawalStatusConfirming WithdrawalStatus = "confirming"
	WithdrawalStatusConfirmed  WithdrawalStatus = "confirmed"
	WithdrawalStatusFailed     WithdrawalStatus = "failed"
	WithdrawalStatusCancelled  WithdrawalStatus = "cancelled"
)

func (s WithdrawalStatus) Valid() bool {
	switch s {
	case WithdrawalStatusQueued,
		WithdrawalStatusSigning,
		WithdrawalStatusBroadcast,
		WithdrawalStatusConfirming,
		WithdrawalStatusConfirmed,
		WithdrawalStatusFailed,
		WithdrawalStatusCancelled:
		return true
	default:
		return false
	}
}

func (s WithdrawalStatus) Terminal() bool {
	return s == WithdrawalStatusConfirmed || s == WithdrawalStatusFailed ||
		s == WithdrawalStatusCancelled
}

type WithdrawalDestinationType string

const (
	WithdrawalDestinationAddress      WithdrawalDestinationType = "address"
	WithdrawalDestinationWalletOwner  WithdrawalDestinationType = "wallet_owner"
	WithdrawalDestinationTokenAccount WithdrawalDestinationType = "token_account"
)

func (t WithdrawalDestinationType) Valid() bool {
	return t == WithdrawalDestinationAddress || t == WithdrawalDestinationWalletOwner ||
		t == WithdrawalDestinationTokenAccount
}

type WithdrawalFeePolicy string

const (
	WithdrawalFeePolicySlow   WithdrawalFeePolicy = "slow"
	WithdrawalFeePolicyNormal WithdrawalFeePolicy = "normal"
	WithdrawalFeePolicyFast   WithdrawalFeePolicy = "fast"
)

func (p WithdrawalFeePolicy) Valid() bool {
	return p == WithdrawalFeePolicySlow || p == WithdrawalFeePolicyNormal || p == WithdrawalFeePolicyFast
}

type ProjectTransactionSource string

const (
	ProjectTransactionSourceDeposit    ProjectTransactionSource = "deposit"
	ProjectTransactionSourceWithdrawal ProjectTransactionSource = "withdrawal"
	ProjectTransactionSourceSweep      ProjectTransactionSource = "sweep"
	ProjectTransactionSourceManual     ProjectTransactionSource = "manual"
)

func (s ProjectTransactionSource) Valid() bool {
	return s == ProjectTransactionSourceDeposit || s == ProjectTransactionSourceWithdrawal ||
		s == ProjectTransactionSourceSweep || s == ProjectTransactionSourceManual
}

// CanonicalAsset maps the chain_assets table, including its logical CoinID.
// Both the table and that column live in migration 1. ChainAsset remains the
// compatibility type used by earlier code.
type CanonicalAsset struct {
	ID                 uuid.UUID `gorm:"type:uuid;primaryKey"`
	LegacyTokenID      *uuid.UUID
	CoinID             uuid.UUID `gorm:"type:uuid"`
	BlockchainID       uuid.UUID `gorm:"type:uuid"`
	AssetKey           string
	Standard           AssetStandard
	AmountModel        ledger.AmountModel
	Decimals           *int
	Identity           datatypes.JSON `gorm:"type:jsonb;not null"`
	RegisteredRevision int64
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

func (CanonicalAsset) TableName() string { return "chain_assets" }

type ChainAssetState struct {
	ChainAssetID      uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID      uuid.UUID `gorm:"type:uuid"`
	State             ChainAssetLifecycleState
	ReasonCode        *string
	DepositEnabled    bool
	WithdrawEnabled   bool
	SweepEnabled      bool
	AllowlistRevision int64
	VerifiedPosition  *int64
	VerifiedBlockHash *string
	Verification      datatypes.JSON `gorm:"type:jsonb;not null"`
	CreatedAt         time.Time
	UpdatedAt         time.Time
	Asset             CanonicalAsset `gorm:"foreignKey:ChainAssetID,BlockchainID;references:ID,BlockchainID"`
}

type DepositWallet struct {
	ID                          uuid.UUID `gorm:"type:uuid;primaryKey"`
	ProjectID                   uuid.UUID `gorm:"type:uuid"`
	BlockchainID                uuid.UUID `gorm:"type:uuid"`
	WalletID                    *uuid.UUID
	ExternalID                  string
	RequestedAddressType        string
	ActualAddressType           *string
	Address                     *string
	RoutingTag                  *int64
	Status                      DepositWalletStatus
	HistorySyncStatus           DepositHistorySyncStatus
	HistorySyncFailureCode      *string
	HistorySyncFailureMessage   *string
	HistorySyncFailureRetryable *bool
	HistorySyncCompletedAt      *time.Time
	AttemptCount                int
	MaxAttempts                 int
	NextAttemptAt               *time.Time
	LastAttemptAt               *time.Time
	LeaseOwner                  *string
	LeaseAcquiredAt             *time.Time
	LeaseExpiresAt              *time.Time
	LastError                   *string
	LastErrorAt                 *time.Time
	FailureCode                 *string
	FailureMessage              *string
	FailureRetryable            *bool
	CompletedAt                 *time.Time
	RequestedBy                 string
	CreatedAt                   time.Time
	UpdatedAt                   time.Time
}

type DepositWalletRequestedAsset struct {
	DepositWalletID   uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID      uuid.UUID `gorm:"type:uuid"`
	ChainAssetID      uuid.UUID `gorm:"type:uuid;primaryKey"`
	AllowlistRevision int64
	CreatedAt         time.Time
}

type Withdrawal struct {
	ID                 uuid.UUID `gorm:"type:uuid;primaryKey"`
	ProjectID          uuid.UUID `gorm:"type:uuid"`
	BlockchainID       uuid.UUID `gorm:"type:uuid"`
	ChainAssetID       uuid.UUID `gorm:"type:uuid"`
	AllowlistRevision  int64
	Source             string
	Amount             ledger.ExactAmount `gorm:"type:numeric;not null"`
	RawAmount          string
	DestinationType    WithdrawalDestinationType
	DestinationAddress string
	DestinationTag     *int64
	DestinationMemo    *string
	FeePolicy          WithdrawalFeePolicy
	Status             WithdrawalStatus
	ChainTransactionID *uuid.UUID
	TxHash             *string
	AttemptCount       int
	MaxAttempts        int
	NextAttemptAt      *time.Time
	LastAttemptAt      *time.Time
	LeaseOwner         *string
	LeaseAcquiredAt    *time.Time
	LeaseExpiresAt     *time.Time
	LastError          *string
	LastErrorAt        *time.Time
	FailureCode        *string
	FailureMessage     *string
	FailureRetryable   *bool
	RequestedBy        string
	BroadcastAt        *time.Time
	CompletedAt        *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

type ProjectChainTransaction struct {
	ProjectID          uuid.UUID `gorm:"type:uuid;primaryKey"`
	ChainTransactionID uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID       uuid.UUID `gorm:"type:uuid"`
	Source             ProjectTransactionSource
	CreatedAt          time.Time
}

// ProjectChainTransactionRole is the append-only multi-role visibility view.
// The compatibility ProjectChainTransaction row remains while callers migrate.
type ProjectChainTransactionRole struct {
	ProjectID          uuid.UUID                `gorm:"type:uuid;primaryKey"`
	ChainTransactionID uuid.UUID                `gorm:"type:uuid;primaryKey"`
	BlockchainID       uuid.UUID                `gorm:"type:uuid"`
	Role               ProjectTransactionSource `gorm:"type:varchar(16);primaryKey"`
	CreatedAt          time.Time
}

func (ProjectChainTransactionRole) TableName() string { return "project_chain_transaction_roles" }
