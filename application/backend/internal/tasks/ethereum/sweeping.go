package ethereum

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	eth_models "fiatless/pkg/blockchains/ethereum/models"
	"fiatless/pkg/blockchains/ethereum/utils/address"
	eth_wallet "fiatless/pkg/blockchains/ethereum/utils/wallet"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type SweepingTask struct {
	sweepingSession *models.SweepingSession
	wallets         []*eth_wallet.EthereumWallet
	mainWallet      *eth_wallet.EthereumWallet
	targetAddress   *address.EthereumAddress
	repositories    *repositories.Repositories
}

func NewSweepingTask(sweepingSession *models.SweepingSession, wallets []*eth_wallet.EthereumWallet, mainWallet *eth_wallet.EthereumWallet, targetAddress *address.EthereumAddress, repositories *repositories.Repositories) *SweepingTask {
	return &SweepingTask{
		sweepingSession: sweepingSession,
		wallets:         wallets,
		mainWallet:      mainWallet,
		targetAddress:   targetAddress,
		repositories:    repositories,
	}
}

func (t *SweepingTask) Do(ctx context.Context) error {
	if err := t.repositories.SweepingSession.UpdateSweepingSessionStatus(ctx, t.sweepingSession.ID, models.SweepingSessionStatusRunning); err != nil {
		return err
	}

	token, err := t.repositories.Token.GetToken(ctx, &models.Token{ID: t.sweepingSession.TokenID})
	if err != nil {
		_ = t.repositories.SweepingSession.UpdateSweepingSessionStatus(ctx, t.sweepingSession.ID, models.SweepingSessionStatusFailed)
		return err
	}

	var tokenAddress *address.EthereumAddress
	if token.Type != models.TokenTypeNative {
		if token.ContractAddress == nil {
			_ = t.repositories.SweepingSession.UpdateSweepingSessionStatus(ctx, t.sweepingSession.ID, models.SweepingSessionStatusFailed)
			return errors.New("evm token contract address is empty")
		}
		parsed, err := address.NewEthereumAddressFromString(*token.ContractAddress)
		if err != nil {
			_ = t.repositories.SweepingSession.UpdateSweepingSessionStatus(ctx, t.sweepingSession.ID, models.SweepingSessionStatusFailed)
			return err
		}
		tokenAddress = parsed
	}

	// The destination is credited in the ledger only when it is the main wallet we
	// consolidate into; an arbitrary external target is recorded as a debit on the
	// source only (we don't track balances for addresses we don't control).
	creditDestination := strings.EqualFold(t.targetAddress.String(), t.mainWallet.GetAddress().String())

	hadErrors := false
	for _, wallet := range t.wallets {
		amount, gasBalance, err := t.getSweepBalances(wallet, tokenAddress)
		if err != nil {
			hadErrors = true
			if recordErr := t.recordFailedSweep(ctx, token.ID, wallet.GetAddress().String(), decimal.Zero, err); recordErr != nil {
				return recordErr
			}
			continue
		}

		if amount.LessThan(t.sweepingSession.MinAmountThreshold) {
			continue
		}
		if tokenAddress != nil && !gasBalance.IsPositive() {
			hadErrors = true
			if err := t.recordFailedSweep(ctx, token.ID, wallet.GetAddress().String(), amount, errors.New("insufficient native balance for gas")); err != nil {
				return err
			}
			continue
		}

		// Native sweeps must send balance-minus-fee (a full-balance Withdraw can
		// never cover its own fee); token sweeps send the full token amount and pay
		// gas separately from the native balance checked above.
		var withdrawal eth_models.EthereumWithdrawResponse
		if tokenAddress == nil {
			withdrawal, err = wallet.SweepNative(t.targetAddress)
		} else {
			withdrawal, err = wallet.Withdraw(t.targetAddress, amount, tokenAddress)
		}
		if err != nil {
			hadErrors = true
			if recordErr := t.recordFailedSweep(ctx, token.ID, wallet.GetAddress().String(), amount, err); recordErr != nil {
				return recordErr
			}
			continue
		}

		// Record the sweep. When consolidating into the main wallet, credit it
		// (positive amount) so its balance reflects the inflow; for an external
		// target, debit the source instead so we don't fabricate a balance for an
		// address we don't control.
		ledgerAddress := t.targetAddress.String()
		ledgerAmount := amount
		if !creditDestination {
			ledgerAddress = wallet.GetAddress().String()
			ledgerAmount = amount.Neg()
		}
		transactionID := uuid.New()
		if err := t.repositories.Transaction.CreateTransaction(ctx, &models.Transaction{
			ID:        transactionID,
			TxID:      withdrawal.TransactionID,
			Fee:       decimal.Zero,
			TokenID:   token.ID,
			ToAddress: ledgerAddress,
			Amount:    ledgerAmount,
			Type:      models.TransactionTypeWithdraw,
			CreatedAt: time.Now(),
			UpdatedAt: time.Now(),
		}); err != nil {
			return fmt.Errorf("create evm sweep transaction %s: %w", withdrawal.TransactionID, err)
		}
		if _, err := t.repositories.Sweep.CreateSweep(ctx, &models.Sweep{
			TransactionID:     transactionID,
			SweepingSessionID: t.sweepingSession.ID,
			CreatedAt:         time.Now(),
		}); err != nil {
			return fmt.Errorf("create evm sweep record: %w", err)
		}
	}

	status := models.SweepingSessionStatusCompleted
	if hadErrors {
		status = models.SweepingSessionStatusFailed
	}
	return t.repositories.SweepingSession.UpdateSweepingSessionStatus(ctx, t.sweepingSession.ID, status)
}

func (t *SweepingTask) getSweepBalances(wallet *eth_wallet.EthereumWallet, tokenAddress *address.EthereumAddress) (decimal.Decimal, decimal.Decimal, error) {
	var erc20Tokens []address.EthereumAddress
	if tokenAddress != nil {
		erc20Tokens = append(erc20Tokens, *tokenAddress)
	}

	balance, err := wallet.GetBalance(true, erc20Tokens)
	if err != nil {
		return decimal.Zero, decimal.Zero, err
	}
	if tokenAddress == nil {
		return balance.ETHBalance, balance.ETHBalance, nil
	}

	for _, tokenBalance := range balance.ERC20Balances {
		if tokenBalance.ContractAddress == *tokenAddress {
			return tokenBalance.Balance, balance.ETHBalance, nil
		}
	}
	return decimal.Zero, balance.ETHBalance, nil
}

func (t *SweepingTask) recordFailedSweep(ctx context.Context, tokenID uuid.UUID, walletAddress string, amount decimal.Decimal, err error) error {
	transactionID := uuid.New()
	errorMessage := err.Error()
	if createErr := t.repositories.Transaction.CreateTransaction(ctx, &models.Transaction{
		ID:        transactionID,
		TxID:      "failed:" + transactionID.String(),
		Fee:       decimal.Zero,
		TokenID:   tokenID,
		ToAddress: walletAddress,
		// A failed sweep moved no funds; recording the attempted amount here would
		// inflate the wallet's computed balance (which is a SUM over its rows).
		Amount:    decimal.Zero,
		Type:      models.TransactionTypeWithdraw,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}); createErr != nil {
		return fmt.Errorf("create failed evm sweep transaction: %w", createErr)
	}
	if _, createErr := t.repositories.Sweep.CreateSweep(ctx, &models.Sweep{
		TransactionID:     transactionID,
		SweepingSessionID: t.sweepingSession.ID,
		ErrorMessage:      &errorMessage,
		CreatedAt:         time.Now(),
	}); createErr != nil {
		return fmt.Errorf("create failed evm sweep record: %w", createErr)
	}
	return nil
}
