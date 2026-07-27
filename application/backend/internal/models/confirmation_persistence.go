package models

import (
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// ConfirmationPolicyMode identifies the network-native finality rule captured
// by a policy version. Count is used for block-count policies; the other modes
// preserve real protocol phases rather than inventing numeric confirmations.
type ConfirmationPolicyMode string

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

// ConfirmationPhase is a protocol phase persisted by phase-based policies.
// A nil phase is meaningful only for a count-based transaction snapshot.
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

func (p ConfirmationPhase) Valid() bool {
	switch p {
	case ConfirmationPhasePending,
		ConfirmationPhaseIncluded,
		ConfirmationPhaseSafe,
		ConfirmationPhaseProcessed,
		ConfirmationPhaseConfirmed,
		ConfirmationPhaseFinalized,
		ConfirmationPhasePendingValidation,
		ConfirmationPhaseValidated:
		return true
	default:
		return false
	}
}

// ChainTransactionState is the protocol-neutral lifecycle exposed to API
// consumers. Confirmation details retain the chain-specific count or phase.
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

// ConfirmationPolicy is one immutable version of a network's confirmation
// rule. The database trigger rejects both updates and deletes.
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

// ConfirmationPolicyHead selects the one active immutable version for a
// blockchain. Updating the head does not affect transactions that already
// captured a policy snapshot.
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

// ChainTransaction is the persisted confirmation read source. Count fields
// are nil for phase policies, while CurrentPhase is nil for count policies.
// Fee is exact and maps to an unbounded PostgreSQL NUMERIC column.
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
