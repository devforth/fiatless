package solana

import (
	"context"
	"errors"
	"fmt"

	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/solana"
	solana_models "fiatless/pkg/blockchains/solana/models"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type TransactionsTask struct {
	BlockchainID  uuid.UUID
	walletManager *solana.WalletManager
	repositories  *repositories.Repositories
	network       models.SolanaNetwork
}

func NewTransactionsTask(blockchainID uuid.UUID, walletManager *solana.WalletManager, repositories *repositories.Repositories) *TransactionsTask {
	return &TransactionsTask{
		BlockchainID:  blockchainID,
		walletManager: walletManager,
		repositories:  repositories,
		network:       constants.GetSolanaNetByBlockchainID(blockchainID),
	}
}

func (t *TransactionsTask) Do(ctx context.Context) error {
	addresses, err := t.walletManager.GetAllAddresses()
	if err != nil {
		return err
	}

	tokenID, err := uuid.Parse(constants.GetSolanaTokenID(t.network))
	if err != nil {
		return fmt.Errorf("parse solana token id: %w", err)
	}

	const maxPagesPerRun = 100
	for page := 0; len(addresses) > 0; page++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if page >= maxPagesPerRun {
			return fmt.Errorf("solana transaction scan exceeded %d pages", maxPagesPerRun)
		}
		next := addresses[:0]
		for _, address := range addresses {
			lastTransactionId, err := t.repositories.Transaction.GetLastTransactionId(ctx, address.String())
			if err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					lastTransactionId = nil
				} else {
					return err
				}
			}
			transactions, err := t.walletManager.Client.GetWalletTransactions(ctx, address, lastTransactionId)
			if err != nil {
				return fmt.Errorf("get solana transactions for wallet %s: %w", address.String(), err)
			}
			for _, transaction := range transactions.Transactions {
				transactionType := models.TransactionTypeDeposit
				if transaction.Amount.IsNegative() {
					transactionType = models.TransactionTypeWithdraw
				}
				if err := t.repositories.Transaction.CreateTransaction(ctx, &models.Transaction{
					ID:        uuid.New(),
					TxID:      transaction.TxID,
					TokenID:   tokenID,
					ToAddress: transaction.Address,
					Amount:    transaction.Amount,
					Fee:       transaction.Fee,
					Type:      transactionType,
					CreatedAt: time.Unix(transaction.Timestamp, 0),
				}); err != nil {
					return fmt.Errorf("create solana transaction %s for wallet %s: %w", transaction.TxID, address.String(), err)
				}
			}
			if len(transactions.Transactions) == solana_models.SolanaLimitTransactions {
				next = append(next, address)
			}
		}
		addresses = next
	}
	return nil
}
