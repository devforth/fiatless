package models

import (
	"time"

	"github.com/google/uuid"
)

// Namespace:Reference is a CAIP-2 chain ID, e.g. eip155:1.
type ChainRuntimeIdentity struct {
	BlockchainID uuid.UUID `gorm:"type:uuid;primaryKey"`
	Namespace    string
	Reference    string
	ActivatedAt  time.Time
	CreatedBy    string
	ChangeReason string
	CreatedAt    time.Time
	Blockchain   Blockchain `gorm:"foreignKey:BlockchainID"`
}

func (ChainRuntimeIdentity) TableName() string { return "chain_runtime_identities" }
