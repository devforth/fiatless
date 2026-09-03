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
