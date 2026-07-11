package ethereum

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	eth_models "fiatless/pkg/blockchains/ethereum/models"
	"fiatless/pkg/blockchains/ethereum/utils/address"
	"fiatless/pkg/registry"
	"fiatless/pkg/utils/set"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const maxBlocksPerCycle uint64 = 100

type BlocksTask struct {
	BlockchainID uuid.UUID
	manager      registry.EVMWalletManager
	repositories *repositories.Repositories
}

func NewBlocksTask(blockchainID uuid.UUID, manager registry.EVMWalletManager, repositories *repositories.Repositories) *BlocksTask {
	return &BlocksTask{
		BlockchainID: blockchainID,
		manager:      manager,
		repositories: repositories,
	}
}

func (t *BlocksTask) Do(ctx context.Context) error {
	wallets, err := t.manager.GetWallets(false)
	if err != nil {
		return fmt.Errorf("get evm wallets: %w", err)
	}
	if len(wallets) == 0 {
		return nil
	}

	walletSet := set.NewSet[address.EthereumAddress]()
	for _, wallet := range wallets {
		if wallet.GetAddress() == nil {
			continue
		}
		walletSet.Add(*wallet.GetAddress())
	}

	latestBlock, err := t.manager.GetEthClient().LatestBlockNumber(ctx)
	if err != nil {
		return fmt.Errorf("get latest evm block: %w", err)
	}

	blockchainParse, err := t.repositories.BlockchainParse.GetBlockchainParse(ctx, t.BlockchainID)
	var startBlock uint64
	if err == nil {
		if blockchainParse.LastBlockNumber == nil {
			startBlock = latestBlock
		} else {
			startBlock = *blockchainParse.LastBlockNumber + 1
		}
	} else {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("get blockchain parse: %w", err)
		}
		if err := t.repositories.BlockchainParse.CreateBlockchainParse(ctx, t.BlockchainID, nil); err != nil {
			return fmt.Errorf("create blockchain parse: %w", err)
		}
		startBlock = latestBlock
	}

	if startBlock > latestBlock {
		return nil
	}

	endBlock := latestBlock
	if startBlock+maxBlocksPerCycle-1 < endBlock {
		endBlock = startBlock + maxBlocksPerCycle - 1
	}

	activeTokens, err := t.repositories.Token.GetActiveTokens(ctx, &models.Token{BlockchainID: t.BlockchainID})
	if err != nil {
		return fmt.Errorf("load active evm tokens: %w", err)
	}

	nativeTokens := make(map[string]models.Token)
	contractTokens := make(map[string]models.Token)
	tokenSet := set.NewSet[address.EthereumAddress]()
	tokenDecimals := make(map[address.EthereumAddress]int)
	for _, token := range activeTokens {
		switch token.Type {
		case models.TokenTypeNative:
			nativeTokens[""] = token
		case models.TokenTypeERC20, models.TokenTypeBEP20:
			if token.ContractAddress == nil {
				continue
			}
			contractAddress, err := address.NewEthereumAddressFromString(*token.ContractAddress)
			if err != nil {
				return fmt.Errorf("parse evm token address %s: %w", *token.ContractAddress, err)
			}
			tokenSet.Add(*contractAddress)
			tokenDecimals[*contractAddress] = token.Decimals
			contractTokens[contractAddress.Hex()] = token
		}
	}

	start := new(big.Int).SetUint64(startBlock)
	end := new(big.Int).SetUint64(endBlock)
	transactions, err := t.manager.GetEthClient().GetTransactions(walletSet, tokenSet, tokenDecimals, len(nativeTokens) > 0, *start, *end)
	if err != nil {
		return fmt.Errorf("parse evm blocks: %w", err)
	}

	for _, tx := range transactions {
		if err := t.persistTransaction(ctx, tx, nativeTokens, contractTokens); err != nil {
			return err
		}
	}

	if err := t.repositories.BlockchainParse.UpdateBlockchainParse(ctx, t.BlockchainID, endBlock); err != nil {
		return fmt.Errorf("update blockchain parse: %w", err)
	}
	return nil
}

func (t *BlocksTask) persistTransaction(ctx context.Context, tx eth_models.Transaction, nativeTokens map[string]models.Token, contractTokens map[string]models.Token) error {
	for _, walletTx := range tx.Transactions {
		token, ok := nativeTokens[""]
		if walletTx.Token != nil {
			var found bool
			token, found = contractTokens[walletTx.Token.Hex()]
			if !found {
				continue
			}
		} else if !ok {
			continue
		}

		transactionType := models.TransactionTypeDeposit
		amount := walletTx.Value
		toAddress := walletTx.Address.String()
		if walletTx.Value.IsNegative() {
			transactionType = models.TransactionTypeWithdraw
		}
		if walletTx.Value.IsZero() {
			transactionType = models.TransactionTypeTransfer
		}

		// Idempotent insert: CreateTransaction's ON CONFLICT DO NOTHING (on the
		// uq_transactions_dedup index) drops duplicates from overlapping scans, so
		// no separate existence pre-check is needed.
		if err := t.repositories.Transaction.CreateTransaction(ctx, &models.Transaction{
			ID:        uuid.New(),
			TxID:      tx.TxID,
			TokenID:   token.ID,
			ToAddress: toAddress,
			Amount:    amount,
			Fee:       tx.Fee,
			Type:      transactionType,
			CreatedAt: time.Now(),
			UpdatedAt: time.Now(),
		}); err != nil {
			return fmt.Errorf("create evm transaction %s: %w", tx.TxID, err)
		}
	}
	return nil
}
