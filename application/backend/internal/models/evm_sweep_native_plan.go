package models

import (
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
)

type EVMSweepNativePlanOutcome string

const (
	EVMSweepNativePlanOutcomeZeroBalance    EVMSweepNativePlanOutcome = "zero_balance"
	EVMSweepNativePlanOutcomeBelowThreshold EVMSweepNativePlanOutcome = "below_threshold"
	EVMSweepNativePlanOutcomeTransfer       EVMSweepNativePlanOutcome = "native_transfer"
)

type EVMSweepFeeMode string

const (
	EVMSweepFeeModeNone    EVMSweepFeeMode = "none"
	EVMSweepFeeModeLegacy  EVMSweepFeeMode = "legacy"
	EVMSweepFeeModeEIP1559 EVMSweepFeeMode = "eip1559"
	// EVMSweepFeeModeTronResource prices a transaction by bytes and energy
	// against governance-set prices; the fee-shape CHECK requires every gas
	// column to be zero under it.
	EVMSweepFeeModeTronResource EVMSweepFeeMode = "tron_resource"
)

// EVMSweepNativePlan is immutable threshold/retain evidence. A
// native_transfer row is also the exact single-leg plan; it has no key, nonce,
// hold, signed bytes, or send authority.
type EVMSweepNativePlan struct {
	ID                       uuid.UUID                 `gorm:"type:uuid;primaryKey"`
	EVMSweepItemID           uuid.UUID                 `gorm:"column:evm_sweep_item_id;type:uuid;not null"`
	BalanceObservationID     uuid.UUID                 `gorm:"type:uuid;not null"`
	BlockchainID             uuid.UUID                 `gorm:"type:uuid;not null"`
	ChainAssetID             uuid.UUID                 `gorm:"type:uuid;not null"`
	Outcome                  EVMSweepNativePlanOutcome `gorm:"type:varchar(32);not null"`
	SourceAddress            string                    `gorm:"not null"`
	DestinationAddress       string                    `gorm:"not null"`
	EIP155ChainID            *int64                    `gorm:"column:eip155_chain_id"`
	SweepPolicyDigest        string                    `gorm:"not null"`
	BalanceCeilingAtomic     ledger.ExactAmount        `gorm:"type:numeric;not null"`
	MinimumSweepAmountAtomic ledger.ExactAmount        `gorm:"type:numeric;not null"`
	RetainAmountAtomic       ledger.ExactAmount        `gorm:"type:numeric;not null"`
	FeePolicy                string                    `gorm:"type:varchar(16);not null"`
	FeeMode                  EVMSweepFeeMode           `gorm:"type:varchar(16);not null"`
	FeePolicyDigest          string                    `gorm:"not null"`
	FeeProvider              string                    `gorm:"type:varchar(100);not null"`
	FeeObservedBlockPosition int64                     `gorm:"not null"`
	FeeObservedBlockHash     string                    `gorm:"not null"`
	FeeObservedBaseFeeAtomic ledger.ExactAmount        `gorm:"type:numeric;not null"`
	GasLimit                 int64                     `gorm:"not null"`
	LegacyGasPriceAtomic     ledger.ExactAmount        `gorm:"type:numeric;not null"`
	MaxPriorityFeeAtomic     ledger.ExactAmount        `gorm:"type:numeric;not null"`
	MaxFeePerGasAtomic       ledger.ExactAmount        `gorm:"type:numeric;not null"`
	MaximumFeeAtomic         ledger.ExactAmount        `gorm:"type:numeric;not null"`
	AmountAtomic             ledger.ExactAmount        `gorm:"type:numeric;not null"`
	PlanGeneration           int64                     `gorm:"not null"`
	FeeQuoteStartedAt        *time.Time                `gorm:"type:timestamptz(6)"`
	PlannedAt                time.Time                 `gorm:"not null"`
}

func (EVMSweepNativePlan) TableName() string { return "evm_sweep_native_plans" }

// ReplayFence returns the EIP-155 chain id this row commits to, and whether it
// carries one; see EVMSweepBalanceObservation.ReplayFence.
func (row EVMSweepNativePlan) ReplayFence() (int64, bool) {
	if row.EIP155ChainID == nil {
		return 0, false
	}
	return *row.EIP155ChainID, true
}
