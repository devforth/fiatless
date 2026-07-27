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
	// EVMSweepFeeModeTronResource prices a transaction by its byte count and its
	// energy against two governance-set prices, with no gas dimension at all.
	// Migration 34's fee-shape CHECK requires gas_limit, both gas prices, the
	// priority fee and the base fee to be ZERO under this mode — a non-zero in any
	// of them would be a Tron plan claiming an EVM fee dimension.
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
// carries one at all.
//
// The column became nullable in migration 34, and its `> 0` CHECK survived --
// which means NULL is legal and ZERO IS NOT. assert_sweep_chain_identity_pairing
// then requires the value to be present exactly when the network's runtime
// namespace is eip155. So there are three states in the schema and only two are
// reachable: a fence, or no fence. Zero is a write that will be refused.
//
// The two-value form is deliberate. A plain *int64 invites `*row.EIP155ChainID`,
// which panics off EIP-155, and an `OrZero()` helper would invite comparing
// against 0 -- the one value the schema forbids. Returning (value, ok) makes the
// compiler force every caller to say which case it means.
func (row EVMSweepNativePlan) ReplayFence() (int64, bool) {
	if row.EIP155ChainID == nil {
		return 0, false
	}
	return *row.EIP155ChainID, true
}

// EIP155Fence returns a pointer to an EIP-155 chain id.
//
// It exists because Go has no address-of for a literal, and the alternative --
// declaring a local variable at each call site -- is how two rows end up sharing
// one variable, so that mutating the fence for one silently changes the other.
//
// Off EIP-155 the correct value is nil, not EIP155Fence(0): the column keeps its
// `> 0` CHECK, so zero is a write the database refuses, and
// assert_sweep_chain_identity_pairing keys on IS NULL.
func EIP155Fence(chainID int64) *int64 { return &chainID }
