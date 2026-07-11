package bitcoin

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/bitcoin"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

type BlocksTask struct {
	BlockchainID  uuid.UUID
	walletManager *bitcoin.WalletManager
	repositories  *repositories.Repositories
}

func NewBlocksTask(blockchainID uuid.UUID, walletManager *bitcoin.WalletManager, repositories *repositories.Repositories) *BlocksTask {
	return &BlocksTask{
		BlockchainID:  blockchainID,
		walletManager: walletManager,
		repositories:  repositories,
	}
}

func (t *BlocksTask) Do(ctx context.Context) error {
	wallets, err := t.walletManager.GetAllAddresses()
	if err != nil {
		return fmt.Errorf("get bitcoin wallet addresses: %w", err)
	}

	blockchainParse, err := t.repositories.BlockchainParse.GetBlockchainParse(ctx, t.BlockchainID)
	var lastBlockNumber *uint64 = nil
	if err == nil {
		lastBlockNumber = blockchainParse.LastBlockNumber
	} else {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			err = t.repositories.BlockchainParse.CreateBlockchainParse(ctx, t.BlockchainID, nil)
			if err != nil {
				return fmt.Errorf("create bitcoin blockchain parse cursor: %w", err)
			}
		} else {
			return fmt.Errorf("get bitcoin blockchain parse cursor: %w", err)
		}
	}

	walletAddresses := make([]string, len(wallets))
	for i, wallet := range wallets {
		walletAddresses[i] = wallet.String()
	}
	existingUTXOs, err := t.repositories.UTXO.GetUTXOsByWalletAddresses(ctx, walletAddresses)
	if err != nil {
		return err
	}

	utxos := map[string]struct{}{}
	for _, utxo := range existingUTXOs {
		utxos[utxo.Transaction.TxID+"-"+strconv.Itoa(utxo.Vout)] = struct{}{}
	}
	response, err := t.walletManager.Client.ParseBlocks(wallets, utxos, lastBlockNumber)
	if err != nil {
		return err
	}
	network := constants.GetBitcoinNetByBlockchainID(t.BlockchainID)
	bitcoinTokenID, err := uuid.Parse(constants.GetBitcoinTokenID(network))
	if err != nil {
		return fmt.Errorf("parse bitcoin token id: %w", err)
	}
	for _, deposit := range response.Transactions {
		transactionId := uuid.New()
		transaction := &models.Transaction{
			ID:        transactionId,
			TxID:      deposit.TxID,
			TokenID:   bitcoinTokenID,
			ToAddress: "0x",         // TODO: change to null
			Amount:    decimal.Zero, // TODO: change to null
			Fee:       decimal.NewFromFloat(deposit.Fee),
			CreatedAt: time.Unix(deposit.Time, 0),
		}
		if len(deposit.Vin) > 0 && len(deposit.Vout) > 0 {
			transaction.Type = models.TransactionTypeTransfer
		} else if len(deposit.Vout) > 0 {
			transaction.Type = models.TransactionTypeDeposit
		} else {
			transaction.Type = models.TransactionTypeWithdraw
		}
		if err := t.repositories.Transaction.CreateTransaction(ctx, transaction); err != nil {
			return fmt.Errorf("create bitcoin transaction %s: %w", deposit.TxID, err)
		}

		for _, vout := range deposit.Vout {
			amount, err := decimal.NewFromString(vout.Amount)
			if err != nil {
				return fmt.Errorf("parse bitcoin vout amount %s:%d: %w", deposit.TxID, vout.Vout, err)
			}

			scriptPubKeyBytes, err := hex.DecodeString(vout.Scriptpubkeyhex)
			if err != nil {
				return fmt.Errorf("decode bitcoin script pub key %s:%d: %w", deposit.TxID, vout.Vout, err)
			}
			if err := t.repositories.UTXO.CreateUTXO(ctx, &models.UTXO{
				ID:                uuid.New(),
				TransactionID:     transactionId,
				Address:           vout.Address,
				Vout:              vout.Vout,
				ScriptPubKeyBytes: scriptPubKeyBytes,
				Amount:            amount,
			}); err != nil {
				return fmt.Errorf("create bitcoin utxo %s:%d: %w", deposit.TxID, vout.Vout, err)
			}
		}
		for _, vin := range deposit.Vin {
			if err := t.repositories.UTXO.DeleteUTXOByTxIDWithVout(ctx, vin.TxID, vin.Vout); err != nil {
				return fmt.Errorf("delete spent bitcoin utxo %s:%d: %w", vin.TxID, vin.Vout, err)
			}
		}
	}

	err = t.repositories.BlockchainParse.UpdateBlockchainParse(ctx, t.BlockchainID, response.LastBlockNumber)
	if err != nil {
		return err
	}
	return nil
}
