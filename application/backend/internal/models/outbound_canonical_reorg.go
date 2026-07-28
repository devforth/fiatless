package models

import (
	"time"

	"github.com/google/uuid"
)

type OutboundCanonicalReorgStatus string

const (
	OutboundCanonicalReorgStatusOpen              OutboundCanonicalReorgStatus = "open"
	OutboundCanonicalReorgStatusReappeared        OutboundCanonicalReorgStatus = "reappeared"
	OutboundCanonicalReorgStatusOperatorAttention OutboundCanonicalReorgStatus = "operator_attention"
	OutboundCanonicalReorgStatusResolved          OutboundCanonicalReorgStatus = "resolved"
)

func (s OutboundCanonicalReorgStatus) Valid() bool {
	return s == OutboundCanonicalReorgStatusOpen ||
		s == OutboundCanonicalReorgStatusReappeared ||
		s == OutboundCanonicalReorgStatusOperatorAttention ||
		s == OutboundCanonicalReorgStatusResolved
}

func (s OutboundCanonicalReorgStatus) Terminal() bool {
	return s == OutboundCanonicalReorgStatusOperatorAttention ||
		s == OutboundCanonicalReorgStatusResolved
}

type OutboundCanonicalReorgAccountPurpose string

const (
	OutboundCanonicalReorgAccountPurposePrincipal  OutboundCanonicalReorgAccountPurpose = "principal"
	OutboundCanonicalReorgAccountPurposeNetworkFee OutboundCanonicalReorgAccountPurpose = "network_fee"
	// The fence purpose is spelled with the RESERVATION's vocabulary, not the
	// posting's: a rent hold is 'account_rent' and its settlement posting role
	// is 'rent'. Migration 62 maps between the two where it has to.
	OutboundCanonicalReorgAccountPurposeAccountRent OutboundCanonicalReorgAccountPurpose = "account_rent"
)

func (p OutboundCanonicalReorgAccountPurpose) Valid() bool {
	return p == OutboundCanonicalReorgAccountPurposePrincipal ||
		p == OutboundCanonicalReorgAccountPurposeNetworkFee ||
		p == OutboundCanonicalReorgAccountPurposeAccountRent
}

type OutboundCanonicalReorgPostingRole string

const (
	OutboundCanonicalReorgPostingRoleOrphanReversal      OutboundCanonicalReorgPostingRole = "orphan_reversal"
	OutboundCanonicalReorgPostingRoleReappearanceRedebit OutboundCanonicalReorgPostingRole = "reappearance_redebit"
)

func (r OutboundCanonicalReorgPostingRole) Valid() bool {
	return r == OutboundCanonicalReorgPostingRoleOrphanReversal ||
		r == OutboundCanonicalReorgPostingRoleReappearanceRedebit
}

type OutboundCanonicalReorgCase struct {
	ID                        uuid.UUID `gorm:"type:uuid;primaryKey"`
	WithdrawalID              uuid.UUID `gorm:"type:uuid"`
	ProjectID                 uuid.UUID `gorm:"type:uuid"`
	BlockchainID              uuid.UUID `gorm:"type:uuid"`
	ChainAssetID              uuid.UUID `gorm:"type:uuid"`
	ChainTransactionID        uuid.UUID `gorm:"type:uuid"`
	SignedTransactionIntentID uuid.UUID `gorm:"type:uuid"`
	EVMNonceAllocationID      uuid.UUID `gorm:"column:evm_nonce_allocation_id;type:uuid"`
	Generation                int64
	Status                    OutboundCanonicalReorgStatus
	TxHash                    string
	FormerWithdrawalStatus    WithdrawalStatus
	FormerTransactionState    ChainTransactionState
	FormerInclusionBlockID    uuid.UUID `gorm:"type:uuid"`
	FormerInclusionPosition   int64
	FormerInclusionBlockHash  string
	ReasonCode                string
	AuditEventID              *uuid.UUID `gorm:"type:uuid"`
	DetectedAt                time.Time
	ReappearedAt              *time.Time
	OperatorAttentionAt       *time.Time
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
	ProjectID             uuid.UUID                            `gorm:"type:uuid"`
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
