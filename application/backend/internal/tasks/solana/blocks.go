package solana

import (
	"context"
	"errors"
	"fmt"

	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/solana"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

type BlocksTask struct {
	BlockchainID  uuid.UUID
	walletManager *solana.WalletManager
	repositories  *repositories.Repositories
}

func NewBlocksTask(blockchainID uuid.UUID, walletManager *solana.WalletManager, repositories *repositories.Repositories) *BlocksTask {
	return &BlocksTask{
		BlockchainID:  blockchainID,
		walletManager: walletManager,
		repositories:  repositories,
	}
}

func (t *BlocksTask) Do(ctx context.Context) error {
	wallets, err := t.walletManager.GetAllAddresses()
	if err != nil {
		return err
	}

	// Read last parsed block
	blockchainParse, err := t.repositories.BlockchainParse.GetBlockchainParse(ctx, t.BlockchainID)
	var lastBlockNumber *uint64
	if err == nil {
		lastBlockNumber = blockchainParse.LastBlockNumber
	} else {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if err := t.repositories.BlockchainParse.CreateBlockchainParse(ctx, t.BlockchainID, nil); err != nil {
				return err
			}
		} else {
			return err
		}
	}
	network := constants.GetSolanaNetByBlockchainID(t.BlockchainID)
	// Resolve native SOL token ID from DB (BlockchainID + Native type)
	nativeToken := constants.GetSolanaTokenID(network)
	nativeTokenID, err := uuid.Parse(nativeToken)
	if err != nil {
		return fmt.Errorf("parse solana token id: %w", err)
	}

	// Call client to parse blocks
	resp, err := t.walletManager.Client.ParseBlocks(ctx, wallets, nativeToken, lastBlockNumber)
	if err != nil {
		return err
	}

	// Persist deposits as transactions
	for _, dep := range resp.Deposits {
		amt, err := decimal.NewFromString(dep.Amount)
		if err != nil {
			return fmt.Errorf("parse solana deposit amount for tx %s: %w", dep.TxID, err)
		}
		if err := t.repositories.Transaction.CreateTransaction(ctx, &models.Transaction{
			ID:        uuid.New(),
			TxID:      dep.TxID,
			TokenID:   nativeTokenID,
			ToAddress: dep.ToAddress,
			Amount:    amt,
			Fee:       decimal.Zero,
			Type:      models.TransactionTypeDeposit,
			CreatedAt: time.Unix(dep.Timestamp, 0),
		}); err != nil {
			return fmt.Errorf("create solana deposit transaction %s: %w", dep.TxID, err)
		}
	}

	// Update last parsed block number
	if err := t.repositories.BlockchainParse.UpdateBlockchainParse(ctx, t.BlockchainID, resp.LastBlockNumber); err != nil {
		return err
	}
	return nil
}
