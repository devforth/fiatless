package models

import (
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

type LedgerAccountStatus string

const (
	LedgerAccountStatusActive LedgerAccountStatus = "active"
	LedgerAccountStatusFrozen LedgerAccountStatus = "frozen"
)

type LedgerPostingDirection string

const (
	LedgerPostingDirectionCredit LedgerPostingDirection = "credit"
	LedgerPostingDirectionDebit  LedgerPostingDirection = "debit"
)

type LedgerPostingRole string

const (
	LedgerPostingRoleChainEffect LedgerPostingRole = "chain_effect"
	LedgerPostingRolePrincipal   LedgerPostingRole = "principal"
	LedgerPostingRoleNetworkFee  LedgerPostingRole = "network_fee"
	LedgerPostingRoleRent        LedgerPostingRole = "rent"
	LedgerPostingRoleIssuerFee   LedgerPostingRole = "issuer_fee"
	LedgerPostingRoleAdjustment  LedgerPostingRole = "adjustment"
	LedgerPostingRoleReversal    LedgerPostingRole = "reversal"
)

type LedgerPostingSource string

const (
	LedgerPostingSourceChainEffect          LedgerPostingSource = "chain_effect"
	LedgerPostingSourceWithdrawalSettlement LedgerPostingSource = "withdrawal_settlement"
	LedgerPostingSourceOperatorAdjustment   LedgerPostingSource = "operator_adjustment"
	LedgerPostingSourceReversal             LedgerPostingSource = "reversal"
)

type WithdrawalReservationPurpose string

const (
	WithdrawalReservationPurposePrincipal  WithdrawalReservationPurpose = "principal"
	WithdrawalReservationPurposeNetworkFee WithdrawalReservationPurpose = "network_fee"
	// Lamports that fund a fresh destination token account.
	WithdrawalReservationPurposeAccountRent WithdrawalReservationPurpose = "account_rent"
)

type WithdrawalReservationStatus string

const (
	WithdrawalReservationStatusActive   WithdrawalReservationStatus = "active"
	WithdrawalReservationStatusConsumed WithdrawalReservationStatus = "consumed"
	WithdrawalReservationStatusReleased WithdrawalReservationStatus = "released"
)

type LedgerAccount struct {
	ID               uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID     uuid.UUID `gorm:"type:uuid"`
	ChainAssetID     uuid.UUID `gorm:"type:uuid"`
	Status           LedgerAccountStatus
	LockVersion      int64
	StatusReasonCode *string
	Metadata         datatypes.JSON `gorm:"type:jsonb;not null"`
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

func (LedgerAccount) TableName() string { return "ledger_accounts" }

// Amount is a positive magnitude; Direction carries the sign.
type LedgerPosting struct {
	ID                uuid.UUID `gorm:"type:uuid;primaryKey"`
	LedgerAccountID   uuid.UUID `gorm:"type:uuid"`
	BlockchainID      uuid.UUID `gorm:"type:uuid"`
	ChainAssetID      uuid.UUID `gorm:"type:uuid"`
	Direction         LedgerPostingDirection
	Amount            ledger.ExactAmount `gorm:"type:numeric;not null"`
	Role              LedgerPostingRole
	SourceType        LedgerPostingSource
	ChainEffectID     *uuid.UUID
	WithdrawalID      *uuid.UUID
	AuditEventID      *uuid.UUID
	ReversesPostingID *uuid.UUID
	Description       *string
	CreatedBy         string
	EffectiveAt       time.Time
	CreatedAt         time.Time
}

func (LedgerPosting) TableName() string { return "ledger_postings" }
