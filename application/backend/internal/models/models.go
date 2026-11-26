package models

import (
	"time"

	"fiatless/pkg/blockchains/kernel"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// Aliases: the types live in kernel so pkg/ can use them without importing internal/.
type (
	BlockchainNetwork = kernel.BlockchainNetwork
	EthereumNetwork   = kernel.EthereumNetwork
	TronNetwork       = kernel.TronNetwork
	BSCNetwork        = kernel.BSCNetwork
	BitcoinNetwork    = kernel.BitcoinNetwork
	SolanaNetwork     = kernel.SolanaNetwork
	XRPLNetwork       = kernel.XRPLNetwork
)

const (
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
	Chain       Chain `gorm:"foreignKey:ChainID"`
}

type Wallet struct {
	ID             uuid.UUID `gorm:"type:uuid;primary_key"`
	Address        string
	MetaID         uuid.UUID `gorm:"type:uuid"`
	Index          uint32
	DerivationPath string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type WalletMeta struct {
	ID           uuid.UUID `gorm:"type:uuid;primary_key"`
	MainWallet   string
	LastIndex    uint32
	BlockchainID uuid.UUID `gorm:"type:uuid"`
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
