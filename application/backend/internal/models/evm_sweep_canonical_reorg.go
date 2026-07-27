package models

import (
	"time"

	"github.com/google/uuid"
)

// Models for migration 30 (EVM sweep canonical reorg safety). A case is the
// durable overlay that keeps a settled sweep leg fenced after a reorg took its
// transaction off the chain, until the exact same transaction reappears.

type EVMSweepCanonicalReorgStatus string

const (
	EVMSweepCanonicalReorgStatusOpen              EVMSweepCanonicalReorgStatus = "open"
	EVMSweepCanonicalReorgStatusReappeared        EVMSweepCanonicalReorgStatus = "reappeared"
	EVMSweepCanonicalReorgStatusOperatorAttention EVMSweepCanonicalReorgStatus = "operator_attention"
	EVMSweepCanonicalReorgStatusResolved          EVMSweepCanonicalReorgStatus = "resolved"
)

func (s EVMSweepCanonicalReorgStatus) Valid() bool {
	switch s {
	case EVMSweepCanonicalReorgStatusOpen, EVMSweepCanonicalReorgStatusReappeared,
		EVMSweepCanonicalReorgStatusOperatorAttention, EVMSweepCanonicalReorgStatusResolved:
		return true
	}
	return false
}

// Terminal reports whether no worker will move this case again. An
// operator_attention case is terminal to code and open to a human.
func (s EVMSweepCanonicalReorgStatus) Terminal() bool {
	return s == EVMSweepCanonicalReorgStatusOperatorAttention ||
		s == EVMSweepCanonicalReorgStatusResolved
}

type EVMSweepCanonicalReorgAccountPurpose string

const (
	EVMSweepCanonicalReorgAccountPurposePrincipal  EVMSweepCanonicalReorgAccountPurpose = "principal"
	EVMSweepCanonicalReorgAccountPurposeNetworkFee EVMSweepCanonicalReorgAccountPurpose = "network_fee"
)

func (p EVMSweepCanonicalReorgAccountPurpose) Valid() bool {
	return p == EVMSweepCanonicalReorgAccountPurposePrincipal ||
		p == EVMSweepCanonicalReorgAccountPurposeNetworkFee
}

type EVMSweepCanonicalReorgCase struct {
	ID                        uuid.UUID                    `gorm:"type:uuid;primaryKey"`
	EVMSweepLegExecutionID    uuid.UUID                    `gorm:"column:evm_sweep_leg_execution_id;type:uuid"`
	ProjectID                 uuid.UUID                    `gorm:"type:uuid"`
	BlockchainID              uuid.UUID                    `gorm:"type:uuid"`
	ChainAssetID              uuid.UUID                    `gorm:"type:uuid"`
	ChainTransactionID        uuid.UUID                    `gorm:"type:uuid"`
	SignedTransactionIntentID uuid.UUID                    `gorm:"type:uuid"`
	TransactionLinkID         uuid.UUID                    `gorm:"type:uuid"`
	FeeReservationID          uuid.UUID                    `gorm:"type:uuid"`
	Generation                int64                        ``
	Status                    EVMSweepCanonicalReorgStatus `gorm:"type:varchar(32)"`
	TxHash                    string                       ``
	SourceAddress             string                       ``
	DestinationAddress        string                       ``
	FormerExecutionStatus     string                       ``
	FormerTransactionState    ChainTransactionState        `gorm:"type:varchar(16)"`
	FormerInclusionBlockID    uuid.UUID                    `gorm:"type:uuid"`
	FormerInclusionPosition   int64                        ``
	FormerInclusionBlockHash  string                       ``
	ReasonCode                string                       ``
	AttentionReasonCode       *string                      ``
	AuditEventID              *uuid.UUID                   `gorm:"type:uuid"`
	DetectedBy                string                       ``
	DetectedAt                time.Time                    ``
	ReappearedAt              *time.Time                   ``
	OperatorAttentionAt       *time.Time                   ``
	ResolvedAt                *time.Time                   ``
	CreatedAt                 time.Time                    ``
	UpdatedAt                 time.Time                    ``
}

func (EVMSweepCanonicalReorgCase) TableName() string {
	return "evm_sweep_canonical_reorg_cases"
}

type EVMSweepCanonicalReorgAccountFence struct {
	CaseID                uuid.UUID                            `gorm:"type:uuid;primaryKey"`
	ProjectAssetAccountID uuid.UUID                            `gorm:"type:uuid;primaryKey"`
	ProjectID             uuid.UUID                            `gorm:"type:uuid"`
	BlockchainID          uuid.UUID                            `gorm:"type:uuid"`
	ChainAssetID          uuid.UUID                            `gorm:"type:uuid"`
	Purpose               EVMSweepCanonicalReorgAccountPurpose `gorm:"type:varchar(16);primaryKey"`
	CreatedAt             time.Time                            ``
}

func (EVMSweepCanonicalReorgAccountFence) TableName() string {
	return "evm_sweep_canonical_reorg_account_fences"
}
