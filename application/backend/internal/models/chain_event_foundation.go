package models

import (
	"time"

	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// AssetStandard identifies how an on-chain deployment is addressed and
// decoded. Native assets (including BTC) use AssetStandardNative; the concrete
// blockchain determines the native protocol. Bitcoin script/address classes
// are properties of UTXO effects, not separate assets.
type AssetStandard string

const (
	AssetStandardNative          AssetStandard = "native"
	AssetStandardEVMERC20        AssetStandard = "evm_erc20"
	AssetStandardTronTRC10       AssetStandard = "tron_trc10"
	AssetStandardTronTRC20       AssetStandard = "tron_trc20"
	AssetStandardSolanaSPL       AssetStandard = "solana_spl"
	AssetStandardSolanaToken2022 AssetStandard = "solana_token_2022"
	AssetStandardXRPLIssued      AssetStandard = "xrpl_issued"
	// AssetStandardLegacyContract is migration-only compatibility for a custom
	// pre-v1 token type. A scanner must not treat it as a known token standard.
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

func (s ChainBlockStatus) Valid() bool {
	return s == ChainBlockStatusObserved || s == ChainBlockStatusCanonical ||
		s == ChainBlockStatusOrphaned || s == ChainBlockStatusSkipped
}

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

// AssetAllowlistRevision is a complete immutable parsing snapshot for a
// concrete network. There is intentionally no UpdatedAt field.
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

// ChainAsset extends the compatibility Token row with canonical on-chain
// identity. XRPL issued assets use a nil Decimals and xrpl_decimal amount model;
// integer-based chains use atomic_integer plus explicit display decimals.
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

// ChainBlock stores competing observations at one position. Status controls
// canonicality: at most one canonical/skipped row may exist for a position.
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

// ChainSyncCheckpoint records the next unit of live node work. Historical
// indexer backfill has separate per-wallet cursors and must not advance this.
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

// ChainEvent is the provenance-aware envelope shared by live node parsing and
// bounded historical indexer backfill. EventKey must be source-independent.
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

// ChainEffect is a signed, exact state delta. Amount is serialized to NUMERIC
// without a typmod; RawAmount preserves the canonical upstream representation.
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
