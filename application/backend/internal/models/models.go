package models

import (
	"time"

	"fiatless/pkg/blockchains/kernel"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/datatypes"
)

// Aliases: the types live in kernel so pkg/ can use them without importing internal/.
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

// Coin is the cross-chain asset (e.g. USDT); external systems key on Coin.ID.
type Coin struct {
	ID        uuid.UUID `gorm:"type:uuid;primary_key"`
	Code      string    `gorm:"uniqueIndex"`
	Name      string
	Symbol    string
	LogoURL   string
	IsActive  bool
	Meta      *datatypes.JSON `gorm:"type:jsonb"`
	CreatedAt time.Time
	UpdatedAt time.Time
	Tokens    []Token `gorm:"foreignKey:CoinID"`
}

// Chain is a family (e.g. Tron); its networks are Blockchain rows.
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
	CreatedAt       time.Time
	UpdatedAt       time.Time
	Blockchain      Blockchain `gorm:"foreignKey:BlockchainID"`
	Coin            Coin       `gorm:"foreignKey:CoinID"`
}

// Blockchain is one network of a Chain (e.g. Tron MAINNET).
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
