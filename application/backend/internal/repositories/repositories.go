package repositories

import (
	"gorm.io/gorm"
)

type Repositories struct {
	Token            TokenRepository
	Coin             CoinRepository
	Blockchain       BlockchainRepository
	Chain            ChainRepository
	Wallet           WalletRepository
	WalletMeta       WalletMetaRepository
	Transaction      TransactionRepository
	BlockchainParse  BlockchainParseRepository
	SweepingSession  SweepingSessionRepository
	Sweep            SweepRepository
	UTXO             UTXORepository
	WalletSyncCursor WalletSyncCursorRepository
}

func NewRepositories(db *gorm.DB) *Repositories {
	return &Repositories{
		Token:            NewSQLTokenRepository(db),
		Coin:             NewSQLCoinRepository(db),
		Blockchain:       NewSQLBlockchainRepository(db),
		Chain:            NewSQLChainRepository(db),
		Wallet:           NewSQLWalletRepository(db),
		WalletMeta:       NewSQLWalletMetaRepository(db),
		Transaction:      NewSQLTransactionRepository(db),
		BlockchainParse:  NewSQLBlockchainParseRepository(db),
		SweepingSession:  NewSQLSweepingSessionRepository(db),
		Sweep:            NewSQLSweepRepository(db),
		UTXO:             NewSQLUTXORepository(db),
		WalletSyncCursor: NewSQLWalletSyncCursorRepository(db),
	}
}
