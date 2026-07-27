package models

import (
	"time"

	"github.com/google/uuid"
)

// ChainSignerBinding freezes the custody derivation namespace behind a
// blockchain UUID. Database triggers reject mutation and deletion.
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
