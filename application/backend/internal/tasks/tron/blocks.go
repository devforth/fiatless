package tron

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/tron"
	tron_models "fiatless/pkg/blockchains/tron/models"
)

type BlocksTask struct {
	BlockchainID  uuid.UUID
	walletManager *tron.WalletManager
	repositories  *repositories.Repositories
}

func NewBlocksTask(blockchainID uuid.UUID, walletManager *tron.WalletManager, repositories *repositories.Repositories) *BlocksTask {
	return &BlocksTask{
		BlockchainID:  blockchainID,
		walletManager: walletManager,
		repositories:  repositories,
	}
}

func (t *BlocksTask) Do(ctx context.Context) error {
	wallets, err := t.walletManager.GetAllAddresses()
	if err != nil {
		return fmt.Errorf("get tron addresses: %w", err)
	}
	blockchainParse, err := t.repositories.BlockchainParse.GetBlockchainParse(ctx, t.BlockchainID)
	var lastBlockNumber *uint64 = nil
	if err == nil {
		lastBlockNumber = blockchainParse.LastBlockNumber
	} else {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			err = t.repositories.BlockchainParse.CreateBlockchainParse(ctx, t.BlockchainID, nil)
			if err != nil {
				return fmt.Errorf("create blockchain parse: %w", err)
			}
		} else {
			return fmt.Errorf("get blockchain parse: %w", err)
		}
	}

	tokens := make(map[string]tron_models.TronParseBlocksToken)
	allTokens, err := t.repositories.Token.GetActiveTokens(ctx, &models.Token{
		BlockchainID: t.BlockchainID,
	})
	if err != nil {
		return fmt.Errorf("load active tron tokens: %w", err)
	}
	for _, token := range allTokens {
		key := ""
		if token.ContractAddress != nil {
			key = *token.ContractAddress
		}
		tokens[key] = tron_models.TronParseBlocksToken{
			ID:        token.ID,
			TokenID:   token.ContractAddress,
			TokenType: token.Type,
		}
	}

	response, err := t.walletManager.Client.ParseBlocks(ctx, wallets, tokens, lastBlockNumber)
	if err != nil {
		return fmt.Errorf("parse tron blocks: %w", err)
	}
	transactions := make([]*models.Transaction, 0, len(response.Deposits))
	for _, deposit := range response.Deposits {
		amount, err := decimal.NewFromString(deposit.Amount)
		if err != nil {
			return fmt.Errorf("parse tron deposit amount for tx %s: %w", deposit.TxID, err)
		}
		tokenID, err := uuid.Parse(deposit.TokenID)
		if err != nil {
			return fmt.Errorf("parse tron deposit token for tx %s: %w", deposit.TxID, err)
		}
		transactions = append(transactions, &models.Transaction{
			ID:        uuid.New(),
			TxID:      deposit.TxID,
			TokenID:   tokenID,
			Fee:       decimal.Zero,
			Type:      models.TransactionTypeDeposit,
			ToAddress: deposit.ToAddress,
			Amount:    amount,
			CreatedAt: time.Unix(deposit.Timestamp, 0),
		})
	}

	for _, transaction := range transactions {
		if err := t.repositories.Transaction.CreateTransaction(ctx, transaction); err != nil {
			return fmt.Errorf("create tron deposit transaction %s: %w", transaction.TxID, err)
		}
	}
	err = t.repositories.BlockchainParse.UpdateBlockchainParse(ctx, t.BlockchainID, response.LastBlockNumber)
	if err != nil {
		return fmt.Errorf("update blockchain parse: %w", err)
	}
	return nil
}
