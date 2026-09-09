package repositories

import (
	"gorm.io/gorm"
)

type Repositories struct {
	DB         *gorm.DB
	Token      *SQLTokenRepository
	Coin       *SQLCoinRepository
	Blockchain *SQLBlockchainRepository
	Chain      *SQLChainRepository
	Wallet     *SQLWalletRepository
	WalletMeta *SQLWalletMetaRepository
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
