package models

import (
	"time"

	"fiatless/pkg/blockchains/kernel"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/datatypes"
)

// The domain value types live in pkg/blockchains/kernel so the reusable pkg/
// libraries can reference them without importing internal/. They are re-exported
// here (aliases + constant re-exports) so existing persistence code keeps using
// models.* names unchanged.
type (
	TokenType         = kernel.TokenType
	BlockchainNetwork = kernel.BlockchainNetwork
	TransactionType   = kernel.TransactionType
	EthereumNetwork   = kernel.EthereumNetwork
	TronNetwork       = kernel.TronNetwork
	BSCNetwork        = kernel.BSCNetwork
	BitcoinNetwork    = kernel.BitcoinNetwork
	SolanaNetwork     = kernel.SolanaNetwork
	XRPLNetwork       = kernel.XRPLNetwork
)

const (
	TokenTypeTRC20  = kernel.TokenTypeTRC20
	TokenTypeTRC10  = kernel.TokenTypeTRC10
	TokenTypeNative = kernel.TokenTypeNative
	TokenTypeERC20  = kernel.TokenTypeERC20
	TokenTypeBEP20  = kernel.TokenTypeBEP20

	TransactionTypeDeposit  = kernel.TransactionTypeDeposit
	TransactionTypeWithdraw = kernel.TransactionTypeWithdraw
	TransactionTypeTransfer = kernel.TransactionTypeTransfer

	TronTestnetNile        = kernel.TronTestnetNile
	EthereumTestnetSepolia = kernel.EthereumTestnetSepolia
	BSCTestnet             = kernel.BSCTestnet
	TronMainnet            = kernel.TronMainnet
	EthereumMainnet        = kernel.EthereumMainnet
	BSCMainnet             = kernel.BSCMainnet
	BitcoinSignet          = kernel.BitcoinSignet
	BitcoinMainnet         = kernel.BitcoinMainnet
	SolanaDevnet           = kernel.SolanaDevnet
	SolanaMainnet          = kernel.SolanaMainnet
	XRPLTestnet            = kernel.XRPLTestnet
	XRPLMainnet            = kernel.XRPLMainnet
)

//**** SQL Models ****//

// Coin is the logical asset identity (e.g. USDT). Display metadata lives here
// once; the per-network deployments live in Tokens, which share this Coin's ID
// via Token.CoinID. External systems use Coin.ID as the stable cross-chain
// asset identifier.
type Coin struct {
	ID          uuid.UUID `gorm:"type:uuid;primary_key"`
	Code        string    `gorm:"uniqueIndex"`
	Name        string
	Symbol      string
	LogoURL     string
	YahooSymbol string
	IsActive    bool
	Meta        *datatypes.JSON `gorm:"type:jsonb"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
	Tokens      []Token `gorm:"foreignKey:CoinID"`
}

// Chain is the logical blockchain family (e.g. Tron). The concrete networks
// (Tron MAINNET, Tron NILE) are Blockchain rows that point back here via
// Blockchain.ChainID. NativeCoinID is the chain's native asset (TRX, ETH, …).
//
// Naming: Chain = logical family; Blockchain = concrete network. Keep that
// distinction in mind — the two are easy to confuse.
type Chain struct {
	ID           uuid.UUID `gorm:"type:uuid;primary_key"`
	Code         string    `gorm:"uniqueIndex"`
	Name         string
	Symbol       string
	NativeCoinID *uuid.UUID `gorm:"type:uuid"`
	LogoURL      string
	IsActive     bool
	Meta         *datatypes.JSON `gorm:"type:jsonb"`
	CreatedAt    time.Time
	UpdatedAt    time.Time
	Networks     []Blockchain `gorm:"foreignKey:ChainID"`
}

type Token struct {
	ID              uuid.UUID `gorm:"type:uuid;primary_key"`
	CoinID          uuid.UUID `gorm:"type:uuid"`
	ContractAddress *string
	Type            TokenType
	Name            string
	Symbol          string
	Decimals        int
	BlockchainID    uuid.UUID `gorm:"type:uuid"`
	LogoURL         string
	YahooSymbol     string
	CreatedAt       time.Time
	UpdatedAt       time.Time
	Blockchain      Blockchain `gorm:"foreignKey:BlockchainID"`
	Coin            Coin       `gorm:"foreignKey:CoinID"`
}

// Blockchain is a concrete network of a Chain (e.g. Tron MAINNET). ChainID
// links it to its logical parent; see Chain for the naming distinction.
type Blockchain struct {
	ID          uuid.UUID `gorm:"type:uuid;primary_key"`
	ChainID     uuid.UUID `gorm:"type:uuid"`
	Name        string
	Symbol      string
	Network     BlockchainNetwork
	LogoURL     string
	ExplorerURL string
	Meta        *datatypes.JSON `gorm:"type:jsonb"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
	Tokens      []Token `gorm:"foreignKey:BlockchainID"`
	Chain       Chain   `gorm:"foreignKey:ChainID"`
}

type BlockchainParse struct {
	BlockchainID    uuid.UUID  `gorm:"type:uuid;primary_key"`
	Blockchain      Blockchain `gorm:"foreignKey:BlockchainID"`
	LastBlockNumber *uint64
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type Wallet struct {
	ID             uuid.UUID `gorm:"type:uuid;primary_key"`
	Address        string
	MetaID         uuid.UUID `gorm:"type:uuid"`
	Meta           WalletMeta
	Index          uint32
	DerivationPath string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type WalletMeta struct {
	ID           uuid.UUID `gorm:"type:uuid;primary_key"`
	MainWallet   string
	LastIndex    uint32
	BlockchainID uuid.UUID  `gorm:"type:uuid"`
	Blockchain   Blockchain `gorm:"foreignKey:BlockchainID"`
}

type Transaction struct {
	ID        uuid.UUID `gorm:"type:uuid;primary_key"`
	TxID      string
	TokenID   uuid.UUID `gorm:"type:uuid"`
	Token     Token     `gorm:"foreignKey:TokenID"`
	ToAddress string
	Amount    decimal.Decimal
	Fee       decimal.Decimal
	Type      TransactionType
	CreatedAt time.Time
	UpdatedAt time.Time
}

// WalletSyncCursor remembers how far the wallet history sync engine
// (internal/walletsync) has consumed one provider stream for one wallet — and,
// for token streams, one token contract. The ledger stays in Transaction; a
// cursor row is engine-internal resume state: position, last error, and when
// the wallet's initial backfill finished. Which position fields are used
// depends on the stream: EVM streams advance by block number, Tron streams by
// block timestamp, signature/marker-paginated chains by tx id or page token.
type WalletSyncCursor struct {
	ID                  uuid.UUID `gorm:"type:uuid;primary_key"`
	Provider            string
	Stream              string
	BlockchainID        uuid.UUID  `gorm:"type:uuid"`
	Blockchain          Blockchain `gorm:"foreignKey:BlockchainID"`
	WalletID            *uuid.UUID `gorm:"type:uuid"`
	WalletAddress       string
	TokenID             *uuid.UUID `gorm:"type:uuid"`
	Token               *Token     `gorm:"foreignKey:TokenID"`
	TokenContract       *string
	LastBlockNumber     *int64
	LastBlockTimestamp  *int64
	LastTxID            *string
	LastPageToken       *string
	BackfillCompletedAt *time.Time
	LastSyncedAt        *time.Time
	LastError           *string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type SweepingSessionStatus string

const (
	SweepingSessionStatusPending   SweepingSessionStatus = "PENDING"
	SweepingSessionStatusRunning   SweepingSessionStatus = "RUNNING"
	SweepingSessionStatusCompleted SweepingSessionStatus = "COMPLETED"
	SweepingSessionStatusFailed    SweepingSessionStatus = "FAILED"
	SweepingSessionStatusCancelled SweepingSessionStatus = "CANCELLED"
)

type SweepingSession struct {
	ID                 uuid.UUID `gorm:"type:uuid;primary_key"`
	WalletMetaID       uuid.UUID `gorm:"type:uuid"`
	TokenID            uuid.UUID `gorm:"type:uuid"`
	MinAmountThreshold decimal.Decimal
	CreatedAt          time.Time
	UpdatedAt          time.Time
	Status             SweepingSessionStatus
	Meta               *datatypes.JSON `gorm:"type:jsonb"`
}

type Sweep struct {
	TransactionID     uuid.UUID `gorm:"type:uuid"`
	SweepingSessionID uuid.UUID `gorm:"type:uuid"`
	ErrorMessage      *string
	CreatedAt         time.Time
}

type UTXO struct {
	ID                uuid.UUID   `gorm:"type:uuid;primary_key"`
	TransactionID     uuid.UUID   `gorm:"type:uuid"`
	Transaction       Transaction `gorm:"foreignKey:TransactionID"`
	Address           string
	Vout              int
	ScriptPubKeyBytes []byte `gorm:"column:scriptpubkeybytes"`
	Amount            decimal.Decimal
}

func (Blockchain) TableName() string {
	return "blockchains"
}

func (Chain) TableName() string {
	return "chains"
}

func (Coin) TableName() string {
	return "coins"
}
