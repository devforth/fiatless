package models

import (
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

type ChainTransactionState string

const (
	ChainTransactionStateDetected   ChainTransactionState = "detected"
	ChainTransactionStateConfirming ChainTransactionState = "confirming"
	ChainTransactionStateConfirmed  ChainTransactionState = "confirmed"
	ChainTransactionStateReverted   ChainTransactionState = "reverted"
)

func (s ChainTransactionState) Valid() bool {
	return s == ChainTransactionStateDetected ||
		s == ChainTransactionStateConfirming ||
		s == ChainTransactionStateConfirmed ||
		s == ChainTransactionStateReverted
}

// Immutable version; a trigger rejects update and delete. A network confirms by a count of blocks.
type ConfirmationPolicy struct {
	ID                        uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID              uuid.UUID `gorm:"type:uuid"`
	Version                   int64     `gorm:"primaryKey"`
	RequiredConfirmationCount *int64
	CreatedBy                 string
	ChangeReason              string
	ActivatedAt               time.Time
	CreatedAt                 time.Time
	Blockchain                Blockchain `gorm:"foreignKey:BlockchainID"`
}

// Moving the head does not affect transactions that already captured a policy snapshot.
type ConfirmationPolicyHead struct {
	BlockchainID  uuid.UUID `gorm:"type:uuid;primaryKey"`
	PolicyID      uuid.UUID `gorm:"type:uuid"`
	PolicyVersion int64
	CreatedAt     time.Time
	Blockchain    Blockchain         `gorm:"foreignKey:BlockchainID"`
	Policy        ConfirmationPolicy `gorm:"foreignKey:PolicyID,PolicyVersion,BlockchainID;references:ID,Version,BlockchainID"`
}

// Its policy's count, snapshotted: the counts are always set.
type ChainTransaction struct {
	ID                         uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID               uuid.UUID `gorm:"type:uuid"`
	TxHash                     string
	InclusionBlockID           *uuid.UUID `gorm:"type:uuid"`
	InclusionPosition          *int64
	InclusionBlockHash         *string
	State                      ChainTransactionState `gorm:"type:text"`
	CanonicalityGeneration     int64
	Succeeded                  *bool
	EffectivePolicyID          uuid.UUID `gorm:"type:uuid"`
	EffectivePolicyVersion     int64
	RequiredConfirmationCount  *int64
	CurrentConfirmationCount   *int64
	RemainingConfirmationCount *int64
	ProgressPercent            *int16
	RequiredPosition           *int64
	ProcessedPosition          *int64
	ConfirmationCalculatedAt   time.Time
	ScannerStale               bool
	ScannerLag                 *int64
	Fee                        *ledger.ExactAmount `gorm:"type:numeric"`
	RawFee                     *string
	SenderAddress              *string
	RecipientAddress           *string
	ConfirmedAt                *time.Time
	RevertedAt                 *time.Time
	Metadata                   datatypes.JSON `gorm:"type:jsonb;not null"`
	CreatedAt                  time.Time
	UpdatedAt                  time.Time
	Blockchain                 Blockchain         `gorm:"foreignKey:BlockchainID"`
	InclusionBlock             *ChainBlock        `gorm:"foreignKey:InclusionBlockID,BlockchainID;references:ID,BlockchainID"`
	EffectivePolicy            ConfirmationPolicy `gorm:"foreignKey:EffectivePolicyID,EffectivePolicyVersion,BlockchainID;references:ID,Version,BlockchainID"`
}
