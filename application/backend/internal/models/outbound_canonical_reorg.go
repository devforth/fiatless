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
