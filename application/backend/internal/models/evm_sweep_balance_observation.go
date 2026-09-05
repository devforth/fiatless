package models

import (
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
)

// EVMSweepBalanceObservation is immutable evidence for one native-balance
// read at an exact canonical EVM block. It cannot authorize signing or send.
type EVMSweepBalanceObservation struct {
	ID                            uuid.UUID          `gorm:"type:uuid;primaryKey"`
	EVMSweepItemID                uuid.UUID          `gorm:"column:evm_sweep_item_id;type:uuid;not null"`
	BlockchainID                  uuid.UUID          `gorm:"type:uuid;not null"`
	CheckpointID                  uuid.UUID          `gorm:"type:uuid;not null"`
	CheckpointVersion             int64              `gorm:"not null"`
	ConfirmationPolicyID          uuid.UUID          `gorm:"type:uuid;not null"`
	ConfirmationPolicyVersion     int64              `gorm:"not null"`
	BlockID                       uuid.UUID          `gorm:"type:uuid;not null"`
	BlockPosition                 int64              `gorm:"not null"`
	BlockHash                     string             `gorm:"not null"`
	SourceAddress                 string             `gorm:"not null"`
	EIP155ChainID                 *int64             `gorm:"column:eip155_chain_id"`
	Provider                      string             `gorm:"not null"`
	ConfirmedEffectsBalanceAtomic ledger.ExactAmount `gorm:"type:numeric;not null"`
	NodeBalanceAtomic             ledger.ExactAmount `gorm:"type:numeric;not null"`
	ObservedAt                    time.Time          `gorm:"not null"`
}

func (EVMSweepBalanceObservation) TableName() string {
	return "evm_sweep_balance_observations"
}

// ReplayFence returns the EIP-155 chain id this row commits to, and whether it
// carries one: the column is nullable with a `> 0` CHECK, so NULL is legal and
// zero is refused, and assert_sweep_chain_identity_pairing requires it exactly
// when the namespace is eip155. The (value, ok) form keeps callers from
// dereferencing off EIP-155 or comparing against the one forbidden value.
func (row EVMSweepBalanceObservation) ReplayFence() (int64, bool) {
	if row.EIP155ChainID == nil {
		return 0, false
	}
	return *row.EIP155ChainID, true
}
