package models

import (
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// Native assets, BTC included, are AssetStandardNative; Bitcoin script classes belong to UTXO effects, not assets.
type AssetStandard string

const (
	AssetStandardNative          AssetStandard = "native"
	AssetStandardEVMERC20        AssetStandard = "evm_erc20"
	AssetStandardTronTRC10       AssetStandard = "tron_trc10"
	AssetStandardTronTRC20       AssetStandard = "tron_trc20"
	AssetStandardSolanaSPL       AssetStandard = "solana_spl"
	AssetStandardSolanaToken2022 AssetStandard = "solana_token_2022"
)

func (s AssetStandard) Valid() bool {
	switch s {
	case AssetStandardNative,
		AssetStandardEVMERC20,
		AssetStandardTronTRC10,
		AssetStandardTronTRC20,
		AssetStandardSolanaSPL,
		AssetStandardSolanaToken2022:
		return true
	default:
		return false
	}
}

type ChainBlockStatus string

const (
	ChainBlockStatusCanonical ChainBlockStatus = "canonical"
	ChainBlockStatusOrphaned  ChainBlockStatus = "orphaned"
)

type ChainFinality string

const (
	ChainFinalityProvisional ChainFinality = "provisional"
	ChainFinalityConfirmed   ChainFinality = "confirmed"
	ChainFinalityFinalized   ChainFinality = "finalized"
)

func (f ChainFinality) Valid() bool {
	return f == ChainFinalityProvisional || f == ChainFinalityConfirmed || f == ChainFinalityFinalized
}

type ChainEventSource string

const (
	ChainEventSourceNode    ChainEventSource = "node"
	ChainEventSourceIndexer ChainEventSource = "indexer"
)

func (s ChainEventSource) Valid() bool {
	return s == ChainEventSourceNode || s == ChainEventSourceIndexer
}

type ChainEventStatus string

const (
	ChainEventStatusObserved  ChainEventStatus = "observed"
	ChainEventStatusCanonical ChainEventStatus = "canonical"
	ChainEventStatusOrphaned  ChainEventStatus = "orphaned"
)

func (s ChainEventStatus) Valid() bool {
	return s == ChainEventStatusObserved || s == ChainEventStatusCanonical || s == ChainEventStatusOrphaned
}

type ChainEffectKind string

const (
	ChainEffectKindBalanceDelta ChainEffectKind = "balance_delta"
	ChainEffectKindFee          ChainEffectKind = "fee"
	ChainEffectKindUTXOCreated  ChainEffectKind = "utxo_created"
	ChainEffectKindUTXOSpent    ChainEffectKind = "utxo_spent"
)

func (k ChainEffectKind) Valid() bool {
	return k == ChainEffectKindBalanceDelta || k == ChainEffectKindFee ||
		k == ChainEffectKindUTXOCreated || k == ChainEffectKindUTXOSpent
}

type AssetAllowlistRevision struct {
	BlockchainID uuid.UUID      `gorm:"type:uuid;primaryKey"`
	Revision     int64          `gorm:"primaryKey"`
	Manifest     datatypes.JSON `gorm:"type:jsonb;not null"`
	ContentHash  string
	CreatedBy    string
	ActivatedAt  time.Time
	CreatedAt    time.Time
	Blockchain   Blockchain `gorm:"foreignKey:BlockchainID"`
}

// At most one canonical row may exist per position.
type ChainBlock struct {
	ID           uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID uuid.UUID `gorm:"type:uuid"`
	Position     int64
	BlockHash    *string
	ParentHash   *string
	BlockTime    *time.Time
	Status       ChainBlockStatus `gorm:"type:text"`
	Metadata     datatypes.JSON   `gorm:"type:jsonb;not null"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
	Blockchain   Blockchain `gorm:"foreignKey:BlockchainID"`
}

// Live node work only; history backfill has its own per-wallet cursors and must not advance this.
type ChainSyncCheckpoint struct {
	ID                   uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID         uuid.UUID `gorm:"type:uuid"`
	Stream               string
	NextPosition         int64
	LastBlockID          *uuid.UUID `gorm:"type:uuid"`
	LastBlockHash        *string
	AllowlistRevision    int64
	Version              int64
	LeaseOwner           *string
	LeaseAcquiredAt      *time.Time
	LeaseExpiresAt       *time.Time
	ObservedPosition     *int64
	ObservedHash         *string
	SafePosition         *int64
	SafeHash             *string
	FinalizedPosition    *int64
	FinalizedHash        *string
	NodeHeadsObservedAt  *time.Time
	LastSuccessfulScanAt *time.Time
	ScannerStale         bool
	ScannerLag           *int64
	HaltedAt             *time.Time
	HaltReason           *string
	LastError            *string
	CreatedAt            time.Time
	UpdatedAt            time.Time
	Blockchain           Blockchain  `gorm:"foreignKey:BlockchainID"`
	LastBlock            *ChainBlock `gorm:"foreignKey:LastBlockID,BlockchainID;references:ID,BlockchainID"`
}

// What a block said of an event's transaction.
type BlockAnswer struct {
	Succeeded *bool               `json:"succeeded"`
	Fee       *ledger.ExactAmount `json:"fee"`
	RawFee    *string             `json:"raw_fee"`
}

// EventKey must be source-independent: live and history derive the same key.
type ChainEvent struct {
	ID                 uuid.UUID  `gorm:"type:uuid;primaryKey"`
	BlockchainID       uuid.UUID  `gorm:"type:uuid"`
	ChainTransactionID *uuid.UUID `gorm:"type:uuid"`
	BlockID            *uuid.UUID `gorm:"type:uuid"`
	BlockPosition      *int64
	BlockHash          *string
	EventKey           string
	TxID               string
	EventKind          string
	Source             ChainEventSource `gorm:"type:text"`
	Status             ChainEventStatus `gorm:"type:text"`
	Finality           ChainFinality    `gorm:"type:text"`
	AllowlistRevision  int64
	EventTime          *time.Time
	Metadata           datatypes.JSON `gorm:"type:jsonb;not null"`
	// The blocks a reorg took this very event from, by hash: a block that comes back must give its answer again.
	RewoundFrom      map[string]BlockAnswer `gorm:"type:jsonb;serializer:json"`
	CreatedAt        time.Time
	UpdatedAt        time.Time
	Blockchain       Blockchain        `gorm:"foreignKey:BlockchainID"`
	Block            *ChainBlock       `gorm:"foreignKey:BlockID,BlockchainID;references:ID,BlockchainID"`
	ChainTransaction *ChainTransaction `gorm:"foreignKey:ChainTransactionID,BlockchainID;references:ID,BlockchainID"`
}

// Signed exact delta; Amount is NUMERIC without a typmod, RawAmount keeps the upstream spelling.
type ChainEffect struct {
	ID           uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID uuid.UUID `gorm:"type:uuid"`
	EventID      uuid.UUID `gorm:"type:uuid"`
	EffectKey    string
	EffectIndex  int
	ChainAssetID uuid.UUID  `gorm:"type:uuid"`
	WalletID     *uuid.UUID `gorm:"type:uuid"`
	Address      string
	Amount       ledger.ExactAmount `gorm:"type:numeric;not null"`
	RawAmount    string
	Kind         ChainEffectKind `gorm:"type:text"`
	Metadata     datatypes.JSON  `gorm:"type:jsonb;not null"`
	CreatedAt    time.Time
	Event        ChainEvent     `gorm:"foreignKey:EventID,BlockchainID;references:ID,BlockchainID"`
	ChainAsset   CanonicalAsset `gorm:"foreignKey:ChainAssetID,BlockchainID;references:ID,BlockchainID"`
	Wallet       *Wallet        `gorm:"foreignKey:WalletID"`
}
