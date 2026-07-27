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
func (row EVMSweepERC20BalanceObservation) ReplayFence() (int64, bool) {
	if row.EIP155ChainID == nil {
		return 0, false
	}
	return *row.EIP155ChainID, true
}
