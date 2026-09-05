package models

import (
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
)

// EVMSweepERC20BalanceObservation is immutable, exact-hash evidence for one
// ERC-20 balance and its source wallet's native gas balance. It cannot
// authorize reservation, signing, or send.
type EVMSweepERC20BalanceObservation struct {
	ID                                  uuid.UUID          `gorm:"type:uuid;primaryKey"`
	EVMSweepItemID                      uuid.UUID          `gorm:"column:evm_sweep_item_id;type:uuid;not null"`
	BlockchainID                        uuid.UUID          `gorm:"type:uuid;not null"`
	TokenChainAssetID                   uuid.UUID          `gorm:"type:uuid;not null"`
	NativeChainAssetID                  uuid.UUID          `gorm:"type:uuid;not null"`
	CheckpointID                        uuid.UUID          `gorm:"type:uuid;not null"`
	CheckpointVersion                   int64              `gorm:"not null"`
	ConfirmationPolicyID                uuid.UUID          `gorm:"type:uuid;not null"`
	ConfirmationPolicyVersion           int64              `gorm:"not null"`
	BlockID                             uuid.UUID          `gorm:"type:uuid;not null"`
	BlockPosition                       int64              `gorm:"not null"`
	BlockHash                           string             `gorm:"not null"`
	SourceAddress                       string             `gorm:"not null"`
	TokenContractAddress                string             `gorm:"not null"`
	EIP155ChainID                       *int64             `gorm:"column:eip155_chain_id"`
	Provider                            string             `gorm:"not null"`
	ConfirmedEffectsTokenBalanceAtomic  ledger.ExactAmount `gorm:"type:numeric;not null"`
	NodeTokenBalanceAtomic              ledger.ExactAmount `gorm:"type:numeric;not null"`
	ConfirmedEffectsNativeBalanceAtomic ledger.ExactAmount `gorm:"type:numeric;not null"`
	NodeNativeBalanceAtomic             ledger.ExactAmount `gorm:"type:numeric;not null"`
	ObservedAt                          time.Time          `gorm:"not null"`
}

func (EVMSweepERC20BalanceObservation) TableName() string {
	return "evm_sweep_erc20_balance_observations"
}

// ReplayFence returns the EIP-155 chain id this row commits to, and whether it
// carries one; see EVMSweepBalanceObservation.ReplayFence.
func (row EVMSweepERC20BalanceObservation) ReplayFence() (int64, bool) {
	if row.EIP155ChainID == nil {
		return 0, false
	}
	return *row.EIP155ChainID, true
}
