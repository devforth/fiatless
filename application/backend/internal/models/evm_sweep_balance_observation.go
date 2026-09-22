package models

import (
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
)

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

// NULL off eip155 and never zero (CHECK > 0); (value, ok) keeps callers from comparing against 0.
func (row EVMSweepBalanceObservation) ReplayFence() (int64, bool) {
	if row.EIP155ChainID == nil {
		return 0, false
	}
	return *row.EIP155ChainID, true
}
