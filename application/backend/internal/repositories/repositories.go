package repositories

import (
	"gorm.io/gorm"
)

type Repositories struct {
	DB         *gorm.DB
	Token      TokenRepository
	Coin       CoinRepository
	Blockchain BlockchainRepository
	Chain      ChainRepository
	Wallet     WalletRepository
	WalletMeta WalletMetaRepository
}

func NewRepositories(db *gorm.DB) *Repositories {
	return &Repositories{
		DB:         db,
		Token:      NewSQLTokenRepository(db),
		Coin:       NewSQLCoinRepository(db),
		Blockchain: NewSQLBlockchainRepository(db),
		Chain:      NewSQLChainRepository(db),
		Wallet:     NewSQLWalletRepository(db),
		WalletMeta: NewSQLWalletMetaRepository(db),
	}
}
