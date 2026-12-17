package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

type BlockchainNetwork string

type (
	EthereumNetwork BlockchainNetwork
	TronNetwork     BlockchainNetwork
	BSCNetwork      BlockchainNetwork
	BitcoinNetwork  BlockchainNetwork
	SolanaNetwork   BlockchainNetwork
	XRPLNetwork     BlockchainNetwork
)

const (
	TronTestnetNile        TronNetwork     = "NILE"
	EthereumTestnetSepolia EthereumNetwork = "SEPOLIA"
	BSCTestnet             BSCNetwork      = "TESTNET"
	TronMainnet            TronNetwork     = "MAINNET"
	EthereumMainnet        EthereumNetwork = "MAINNET"
	BSCMainnet             BSCNetwork      = "MAINNET"
	BitcoinSignet          BitcoinNetwork  = "SIGNET"
	BitcoinMainnet         BitcoinNetwork  = "MAINNET"
	SolanaDevnet           SolanaNetwork   = "DEVNET"
	SolanaMainnet          SolanaNetwork   = "MAINNET"
	XRPLTestnet            XRPLNetwork     = "TESTNET"
	XRPLMainnet            XRPLNetwork     = "MAINNET"
)

// Coin is the cross-chain asset (e.g. USDT); external systems key on Coin.ID.
type Coin struct {
	ID          uuid.UUID `gorm:"type:uuid;primary_key"`
	Code        string    `gorm:"uniqueIndex"`
	Name        string
	Symbol      string
	LogoURL     string
	RateSources *datatypes.JSON `gorm:"type:jsonb"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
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
	ExplorerURL string
	Meta        *datatypes.JSON `gorm:"type:jsonb"`
	CreatedAt   time.Time
	Chain       Chain `gorm:"foreignKey:ChainID"`
}

type Wallet struct {
	ID              uuid.UUID `gorm:"type:uuid;primary_key"`
	Address         string
	MetaID          uuid.UUID `gorm:"type:uuid"`
	DerivationIndex uint32
	DerivationPath  string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type WalletMeta struct {
	ID           uuid.UUID `gorm:"type:uuid;primary_key"`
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
