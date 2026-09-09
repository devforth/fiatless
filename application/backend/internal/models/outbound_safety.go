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
	// WithdrawalReservationPurposeAccountRent is the lamports an SPL payment
	// funds a fresh destination token account with.
	WithdrawalReservationPurposeAccountRent WithdrawalReservationPurpose = "account_rent"
)

type WithdrawalReservationStatus string

const (
	WithdrawalReservationStatusActive   WithdrawalReservationStatus = "active"
	WithdrawalReservationStatusConsumed WithdrawalReservationStatus = "consumed"
	WithdrawalReservationStatusReleased WithdrawalReservationStatus = "released"
)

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
