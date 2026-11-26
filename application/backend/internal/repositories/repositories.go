package repositories

import (
	"gorm.io/gorm"
)

type Repositories struct {
	DB         *gorm.DB
	Coin       *SQLCoinRepository
	Blockchain *SQLBlockchainRepository
	Chain      *SQLChainRepository
	Wallet     *SQLWalletRepository
	WalletMeta *SQLWalletMetaRepository
}

func NewRepositories(db *gorm.DB) *Repositories {
	return &Repositories{
		DB:         db,
		Coin:       NewSQLCoinRepository(db),
		Blockchain: NewSQLBlockchainRepository(db),
		Chain:      NewSQLChainRepository(db),
		Wallet:     NewSQLWalletRepository(db),
		WalletMeta: NewSQLWalletMetaRepository(db),
	}
}
