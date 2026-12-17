package confirmationworker

import (
	"time"

	"github.com/google/uuid"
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

type OutboundCanonicalReorgAccountFence struct {
	CaseID          uuid.UUID                            `gorm:"type:uuid;primaryKey"`
	LedgerAccountID uuid.UUID                            `gorm:"type:uuid;primaryKey"`
	BlockchainID    uuid.UUID                            `gorm:"type:uuid"`
	ChainAssetID    uuid.UUID                            `gorm:"type:uuid"`
	Purpose         OutboundCanonicalReorgAccountPurpose `gorm:"primaryKey"`
	CreatedAt       time.Time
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
