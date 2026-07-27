package models

import (
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
)

type EVMSweepERC20PlanOutcome string

const (
	EVMSweepERC20PlanOutcomeZeroBalance    EVMSweepERC20PlanOutcome = "zero_balance"
	EVMSweepERC20PlanOutcomeBelowThreshold EVMSweepERC20PlanOutcome = "below_threshold"
	EVMSweepERC20PlanOutcomeTransfer       EVMSweepERC20PlanOutcome = "token_transfer"
)

type EVMSweepERC20PlanLegKind string

const (
	EVMSweepERC20PlanLegKindGasTopUp      EVMSweepERC20PlanLegKind = "gas_top_up"
	EVMSweepERC20PlanLegKindTokenTransfer EVMSweepERC20PlanLegKind = "token_transfer"
)

// EVMSweepERC20Plan is immutable threshold, balance-ceiling, policy, and
// aggregate-fee evidence. It contains no key, nonce, hold, signature, or send
// authority.
type EVMSweepERC20Plan struct {
	ID                         uuid.UUID                `gorm:"type:uuid;primaryKey"`
	EVMSweepItemID             uuid.UUID                `gorm:"column:evm_sweep_item_id;type:uuid;not null"`
	ERC20BalanceObservationID  uuid.UUID                `gorm:"column:erc20_balance_observation_id;type:uuid;not null"`
	BlockchainID               uuid.UUID                `gorm:"type:uuid;not null"`
	TokenChainAssetID          uuid.UUID                `gorm:"type:uuid;not null"`
	NativeChainAssetID         uuid.UUID                `gorm:"type:uuid;not null"`
	TokenContractAddress       string                   `gorm:"not null"`
	SourceAddress              string                   `gorm:"not null"`
	TreasuryAddress            string                   `gorm:"not null"`
	EIP155ChainID              *int64                   `gorm:"column:eip155_chain_id"`
	SweepPolicyDigest          string                   `gorm:"not null"`
	TokenBalanceCeilingAtomic  ledger.ExactAmount       `gorm:"type:numeric;not null"`
	NativeBalanceCeilingAtomic ledger.ExactAmount       `gorm:"type:numeric;not null"`
	MinimumSweepAmountAtomic   ledger.ExactAmount       `gorm:"type:numeric;not null"`
	RetainAmountAtomic         ledger.ExactAmount       `gorm:"type:numeric;not null"`
	TokenAmountAtomic          ledger.ExactAmount       `gorm:"type:numeric;not null"`
	FeePolicy                  string                   `gorm:"type:varchar(16);not null"`
	FeePolicyDigest            string                   `gorm:"not null"`
	Outcome                    EVMSweepERC20PlanOutcome `gorm:"type:varchar(32);not null"`
	AggregateMaximumFeeAtomic  ledger.ExactAmount       `gorm:"type:numeric;not null"`
	PlanGeneration             int64                    `gorm:"not null"`
	FeeQuoteStartedAt          *time.Time               `gorm:"type:timestamptz(6)"`
	PlannedAt                  time.Time                `gorm:"not null"`
}

func (EVMSweepERC20Plan) TableName() string { return "evm_sweep_erc20_plans" }

// EVMSweepERC20PlanLeg is one immutable quoted transaction shape. A token
// transfer may depend on a preceding treasury gas top-up.
type EVMSweepERC20PlanLeg struct {
	ID                       uuid.UUID                `gorm:"type:uuid;primaryKey"`
	ERC20PlanID              uuid.UUID                `gorm:"column:erc20_plan_id;type:uuid;not null"`
	BlockchainID             uuid.UUID                `gorm:"type:uuid;not null"`
	Ordinal                  int16                    `gorm:"not null"`
	Kind                     EVMSweepERC20PlanLegKind `gorm:"type:varchar(32);not null"`
	DependsOnLegID           *uuid.UUID               `gorm:"type:uuid"`
	FromAddress              string                   `gorm:"not null"`
	ToAddress                string                   `gorm:"not null"`
	ValueAtomic              ledger.ExactAmount       `gorm:"type:numeric;not null"`
	Calldata                 []byte                   `gorm:"type:bytea;not null"`
	CalldataDigest           string                   `gorm:"not null"`
	FeeObservedBlockPosition int64                    `gorm:"not null"`
	FeeObservedBlockHash     string                   `gorm:"not null"`
	FeeObservedBaseFeeAtomic ledger.ExactAmount       `gorm:"type:numeric;not null"`
	FeeProvider              string                   `gorm:"type:varchar(100);not null"`
	FeeMode                  EVMSweepFeeMode          `gorm:"type:varchar(16);not null"`
	GasLimit                 int64                    `gorm:"not null"`
	LegacyGasPriceAtomic     ledger.ExactAmount       `gorm:"type:numeric;not null"`
	MaxPriorityFeeAtomic     ledger.ExactAmount       `gorm:"type:numeric;not null"`
	MaxFeePerGasAtomic       ledger.ExactAmount       `gorm:"type:numeric;not null"`
	MaximumFeeAtomic         ledger.ExactAmount       `gorm:"type:numeric;not null"`
}

func (EVMSweepERC20PlanLeg) TableName() string { return "evm_sweep_erc20_plan_legs" }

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
func (row EVMSweepERC20Plan) ReplayFence() (int64, bool) {
	if row.EIP155ChainID == nil {
		return 0, false
	}
	return *row.EIP155ChainID, true
}
