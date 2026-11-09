package models

import (
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// Capabilities may be enabled only when active; PostgreSQL enforces it too.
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

type DepositHistorySyncStatus string

const (
	DepositHistorySyncStatusPending   DepositHistorySyncStatus = "pending"
	DepositHistorySyncStatusRunning   DepositHistorySyncStatus = "running"
	DepositHistorySyncStatusCompleted DepositHistorySyncStatus = "completed"
	DepositHistorySyncStatusFailed    DepositHistorySyncStatus = "failed"
)

type WithdrawalStatus string

const (
	WithdrawalStatusQueued     WithdrawalStatus = "queued"
	WithdrawalStatusSigning    WithdrawalStatus = "signing"
	WithdrawalStatusBroadcast  WithdrawalStatus = "broadcast"
	WithdrawalStatusConfirming WithdrawalStatus = "confirming"
	WithdrawalStatusConfirmed  WithdrawalStatus = "confirmed"
	WithdrawalStatusFailed     WithdrawalStatus = "failed"
)

// withdrawals.last_error of a payout the ledger covers but the treasury cannot fund yet.
const (
	WithdrawalHeldBackReserve    = "treasury_reserve_insufficient"
	WithdrawalHeldBackRentExempt = "treasury_rent_exempt_minimum_insufficient"
	WithdrawalHeldBackFunds      = "treasury_funds_insufficient"
)

// Why a queued payout waits; api/fiatless-v1.yaml documents each.
type WithdrawalWaitingReason string

const (
	WithdrawalWaitingTreasuryUnderfunded WithdrawalWaitingReason = "treasury_underfunded"
	WithdrawalWaitingTreasuryBusy        WithdrawalWaitingReason = "treasury_busy"
	WithdrawalWaitingTreasuryNonceDrift  WithdrawalWaitingReason = "treasury_nonce_drift"
	WithdrawalWaitingNetworkUnavailable  WithdrawalWaitingReason = "network_unavailable"
	WithdrawalWaitingReorgInProgress     WithdrawalWaitingReason = "reorg_in_progress"
	WithdrawalWaitingSetAside            WithdrawalWaitingReason = "set_aside"
	WithdrawalWaitingRetryScheduled      WithdrawalWaitingReason = "retry_scheduled"
)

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

// Maps chain_assets; ChainAsset is the older compatibility type over the same table.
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
	ExternalID         *string
	BroadcastAt        *time.Time
	CompletedAt        *time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

type ProjectChainTransaction struct {
	ChainTransactionID uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID       uuid.UUID `gorm:"type:uuid"`
	Source             ProjectTransactionSource
	CreatedAt          time.Time
}

type ProjectChainTransactionRole struct {
	ChainTransactionID uuid.UUID                `gorm:"type:uuid;primaryKey"`
	BlockchainID       uuid.UUID                `gorm:"type:uuid"`
	Role               ProjectTransactionSource `gorm:"type:varchar(16);primaryKey"`
	CreatedAt          time.Time
}

func (ProjectChainTransactionRole) TableName() string { return "project_chain_transaction_roles" }
