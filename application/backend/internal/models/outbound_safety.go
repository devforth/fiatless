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

type ProjectAssetPostingDirection string

const (
	ProjectAssetPostingDirectionCredit ProjectAssetPostingDirection = "credit"
	ProjectAssetPostingDirectionDebit  ProjectAssetPostingDirection = "debit"
)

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

type ProjectAssetPostingSource string

const (
	ProjectAssetPostingSourceChainEffect          ProjectAssetPostingSource = "chain_effect"
	ProjectAssetPostingSourceWithdrawalSettlement ProjectAssetPostingSource = "withdrawal_settlement"
	ProjectAssetPostingSourceOperatorAdjustment   ProjectAssetPostingSource = "operator_adjustment"
	ProjectAssetPostingSourceReversal             ProjectAssetPostingSource = "reversal"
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

type ProjectAssetAccount struct {
	ID               uuid.UUID `gorm:"type:uuid;primaryKey"`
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

// Amount is a positive magnitude; Direction carries the sign.
type ProjectAssetPosting struct {
	ID                    uuid.UUID `gorm:"type:uuid;primaryKey"`
	ProjectAssetAccountID uuid.UUID `gorm:"type:uuid"`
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
