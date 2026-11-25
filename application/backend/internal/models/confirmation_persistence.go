package models

import (
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

type ConfirmationPolicyMode string

// Only count is written; the other modes and the phases below stay as the public spec and the schema still name them.
const (
	ConfirmationPolicyModeCount        ConfirmationPolicyMode = "count"
	ConfirmationPolicyModeSafeTag      ConfirmationPolicyMode = "safe_tag"
	ConfirmationPolicyModeFinalizedTag ConfirmationPolicyMode = "finalized_tag"
	ConfirmationPolicyModeCommitment   ConfirmationPolicyMode = "commitment"
	ConfirmationPolicyModeValidated    ConfirmationPolicyMode = "validated"
)

func (m ConfirmationPolicyMode) Valid() bool {
	switch m {
	case ConfirmationPolicyModeCount,
		ConfirmationPolicyModeSafeTag,
		ConfirmationPolicyModeFinalizedTag,
		ConfirmationPolicyModeCommitment,
		ConfirmationPolicyModeValidated:
		return true
	default:
		return false
	}
}

type ConfirmationPhase string

const (
	ConfirmationPhasePending           ConfirmationPhase = "pending"
	ConfirmationPhaseIncluded          ConfirmationPhase = "included"
	ConfirmationPhaseSafe              ConfirmationPhase = "safe"
	ConfirmationPhaseProcessed         ConfirmationPhase = "processed"
	ConfirmationPhaseConfirmed         ConfirmationPhase = "confirmed"
	ConfirmationPhaseFinalized         ConfirmationPhase = "finalized"
	ConfirmationPhasePendingValidation ConfirmationPhase = "pending_validation"
	ConfirmationPhaseValidated         ConfirmationPhase = "validated"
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

// Immutable version; a trigger rejects update and delete.
type ConfirmationPolicy struct {
	ID                        uuid.UUID              `gorm:"type:uuid;primaryKey"`
	BlockchainID              uuid.UUID              `gorm:"type:uuid"`
	Version                   int64                  `gorm:"primaryKey"`
	Mode                      ConfirmationPolicyMode `gorm:"type:varchar(32)"`
	RequiredConfirmationCount *int64
	TargetPhase               *ConfirmationPhase `gorm:"type:varchar(32)"`
	CreatedBy                 string
	ChangeReason              string
	ActivatedAt               time.Time
	CreatedAt                 time.Time
	Blockchain                Blockchain `gorm:"foreignKey:BlockchainID"`
}

// Moving the head does not affect transactions that already captured a policy snapshot.
type ConfirmationPolicyHead struct {
	BlockchainID     uuid.UUID `gorm:"type:uuid;primaryKey"`
	PolicyID         uuid.UUID `gorm:"type:uuid"`
	PolicyVersion    int64
	ActivatedBy      string
	ActivationReason string
	ActivatedAt      time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
	Blockchain       Blockchain         `gorm:"foreignKey:BlockchainID"`
	Policy           ConfirmationPolicy `gorm:"foreignKey:PolicyID,PolicyVersion,BlockchainID;references:ID,Version,BlockchainID"`
}

// Count is the only mode written: the count fields are set and the phases stay nil.
type ChainTransaction struct {
	ID                         uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID               uuid.UUID `gorm:"type:uuid"`
	TxHash                     string
	InclusionBlockID           *uuid.UUID `gorm:"type:uuid"`
	InclusionPosition          *int64
	InclusionBlockHash         *string
	State                      ChainTransactionState `gorm:"type:varchar(16)"`
	CanonicalityGeneration     int64
	Succeeded                  *bool
	EffectivePolicyID          uuid.UUID `gorm:"type:uuid"`
	EffectivePolicyVersion     int64
	ConfirmationMode           ConfirmationPolicyMode `gorm:"type:varchar(32)"`
	RequiredConfirmationCount  *int64
	TargetPhase                *ConfirmationPhase `gorm:"type:varchar(32)"`
	CurrentConfirmationCount   *int64
	RemainingConfirmationCount *int64
	ProgressPercent            *int16
	RequiredPosition           *int64
	ProcessedPosition          *int64
	CurrentPhase               *ConfirmationPhase `gorm:"type:varchar(32)"`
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
