package models

import (
	"time"

	"github.com/google/uuid"
)

type OutboundCanonicalReorgStatus string

const (
	OutboundCanonicalReorgStatusOpen       OutboundCanonicalReorgStatus = "open"
	OutboundCanonicalReorgStatusReappeared OutboundCanonicalReorgStatus = "reappeared"
	OutboundCanonicalReorgStatusResolved   OutboundCanonicalReorgStatus = "resolved"
)

type OutboundCanonicalReorgAccountPurpose string

const (
	OutboundCanonicalReorgAccountPurposePrincipal  OutboundCanonicalReorgAccountPurpose = "principal"
	OutboundCanonicalReorgAccountPurposeNetworkFee OutboundCanonicalReorgAccountPurpose = "network_fee"
	// Reservation vocabulary, not the posting's: the posting role is 'rent'.
	OutboundCanonicalReorgAccountPurposeAccountRent OutboundCanonicalReorgAccountPurpose = "account_rent"
)

type OutboundCanonicalReorgPostingRole string

const (
	OutboundCanonicalReorgPostingRoleOrphanReversal      OutboundCanonicalReorgPostingRole = "orphan_reversal"
	OutboundCanonicalReorgPostingRoleReappearanceRedebit OutboundCanonicalReorgPostingRole = "reappearance_redebit"
)

type OutboundCanonicalReorgCase struct {
	ID                        uuid.UUID `gorm:"type:uuid;primaryKey"`
	WithdrawalID              uuid.UUID `gorm:"type:uuid"`
	BlockchainID              uuid.UUID `gorm:"type:uuid"`
	ChainAssetID              uuid.UUID `gorm:"type:uuid"`
	ChainTransactionID        uuid.UUID `gorm:"type:uuid"`
	SignedTransactionIntentID uuid.UUID `gorm:"type:uuid"`
	Generation                int64
	Status                    OutboundCanonicalReorgStatus
	TxHash                    string
	FormerWithdrawalStatus    WithdrawalStatus
	FormerTransactionState    ChainTransactionState
	FormerInclusionBlockID    uuid.UUID `gorm:"type:uuid"`
	FormerInclusionPosition   int64
	FormerInclusionBlockHash  string
	AuditEventID              *uuid.UUID `gorm:"type:uuid"`
	ReappearedAt              *time.Time
	ResolvedAt                *time.Time
	CreatedAt                 time.Time
	UpdatedAt                 time.Time
}

func (OutboundCanonicalReorgCase) TableName() string {
	return "outbound_canonical_reorg_cases"
}

type OutboundCanonicalReorgAccountFence struct {
	CaseID                uuid.UUID                            `gorm:"type:uuid;primaryKey"`
	ProjectAssetAccountID uuid.UUID                            `gorm:"type:uuid;primaryKey"`
	BlockchainID          uuid.UUID                            `gorm:"type:uuid"`
	ChainAssetID          uuid.UUID                            `gorm:"type:uuid"`
	Purpose               OutboundCanonicalReorgAccountPurpose `gorm:"primaryKey"`
	CreatedAt             time.Time
}

func (OutboundCanonicalReorgAccountFence) TableName() string {
	return "outbound_canonical_reorg_account_fences"
}

type OutboundCanonicalReorgPostingLink struct {
	CaseID    uuid.UUID                         `gorm:"type:uuid;primaryKey"`
	PostingID uuid.UUID                         `gorm:"type:uuid;primaryKey"`
	Role      OutboundCanonicalReorgPostingRole `gorm:"primaryKey"`
	CreatedAt time.Time
}

func (OutboundCanonicalReorgPostingLink) TableName() string {
	return "outbound_canonical_reorg_posting_links"
}
