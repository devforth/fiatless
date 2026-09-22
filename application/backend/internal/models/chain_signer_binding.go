package models

import (
	"time"

	"github.com/google/uuid"
)

// Freezes a blockchain's custody derivation namespace; triggers reject update and delete.
type ChainSignerBinding struct {
	BlockchainID       uuid.UUID `gorm:"type:uuid;primaryKey"`
	SignerProfile      string
	DerivationScheme   string
	CoinType           int64
	MainAddress        string
	MainDerivationPath string
	ActivatedAt        time.Time
	CreatedBy          string
	ChangeReason       string
	CreatedAt          time.Time
}
