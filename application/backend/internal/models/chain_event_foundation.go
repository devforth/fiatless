package models

import (
	"time"

	"fiatless/internal/ledger"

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
	AssetStandardXRPLIssued      AssetStandard = "xrpl_issued"
	// Migration-only; a scanner must never treat it as a known standard.
	AssetStandardLegacyContract AssetStandard = "legacy_contract"
)

func (s AssetStandard) Valid() bool {
	switch s {
	case AssetStandardNative,
		AssetStandardEVMERC20,
		AssetStandardTronTRC10,
		AssetStandardTronTRC20,
		AssetStandardSolanaSPL,
		AssetStandardSolanaToken2022,
		AssetStandardXRPLIssued,
		AssetStandardLegacyContract:
		return true
	default:
		return false
	}
}

type ChainBlockStatus string

const (
	ChainBlockStatusObserved  ChainBlockStatus = "observed"
	ChainBlockStatusCanonical ChainBlockStatus = "canonical"
	ChainBlockStatusOrphaned  ChainBlockStatus = "orphaned"
	ChainBlockStatusSkipped   ChainBlockStatus = "skipped"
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
	AssetCount   int
	ContentHash  string
	CreatedBy    string
	ActivatedAt  time.Time
	CreatedAt    time.Time
	Blockchain   Blockchain `gorm:"foreignKey:BlockchainID"`
}

// XRPL issued assets have nil Decimals (xrpl_decimal); other chains use atomic_integer with explicit decimals.
type ChainAsset struct {
	ID                 uuid.UUID  `gorm:"type:uuid;primaryKey"`
	LegacyTokenID      *uuid.UUID `gorm:"type:uuid;uniqueIndex"`
	BlockchainID       uuid.UUID  `gorm:"type:uuid"`
	AssetKey           string
	Standard           AssetStandard      `gorm:"type:varchar(32)"`
	AmountModel        ledger.AmountModel `gorm:"type:varchar(32)"`
	Decimals           *int
	Identity           datatypes.JSON `gorm:"type:jsonb;not null"`
	RegisteredRevision int64
	CreatedAt          time.Time
	UpdatedAt          time.Time
	LegacyToken        *Token     `gorm:"foreignKey:LegacyTokenID"`
	Blockchain         Blockchain `gorm:"foreignKey:BlockchainID"`
}

// At most one canonical/skipped row may exist per position.
type ChainBlock struct {
	ID           uuid.UUID `gorm:"type:uuid;primaryKey"`
	BlockchainID uuid.UUID `gorm:"type:uuid"`
	Position     int64
	BlockHash    *string
	ParentHash   *string
	BlockTime    *time.Time
	Status       ChainBlockStatus `gorm:"type:varchar(16)"`
	Finality     ChainFinality    `gorm:"type:varchar(16)"`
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
	Source             ChainEventSource `gorm:"type:varchar(16)"`
	Status             ChainEventStatus `gorm:"type:varchar(16)"`
	Finality           ChainFinality    `gorm:"type:varchar(16)"`
	AllowlistRevision  int64
	EventTime          *time.Time
	Metadata           datatypes.JSON `gorm:"type:jsonb;not null"`
	CreatedAt          time.Time
	UpdatedAt          time.Time
	Blockchain         Blockchain        `gorm:"foreignKey:BlockchainID"`
	Block              *ChainBlock       `gorm:"foreignKey:BlockID,BlockchainID;references:ID,BlockchainID"`
	ChainTransaction   *ChainTransaction `gorm:"foreignKey:ChainTransactionID,BlockchainID;references:ID,BlockchainID"`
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
	Kind         ChainEffectKind `gorm:"type:varchar(32)"`
	Metadata     datatypes.JSON  `gorm:"type:jsonb;not null"`
	CreatedAt    time.Time
	Event        ChainEvent `gorm:"foreignKey:EventID,BlockchainID;references:ID,BlockchainID"`
	ChainAsset   ChainAsset `gorm:"foreignKey:ChainAssetID,BlockchainID;references:ID,BlockchainID"`
	Wallet       *Wallet    `gorm:"foreignKey:WalletID"`
}
