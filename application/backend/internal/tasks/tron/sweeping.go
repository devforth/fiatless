package tron

import (
	"context"
	"errors"
	"fmt"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/blockchains/tron/wallet"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

type SweepingTask struct {
	sweepingSession *models.SweepingSession
	wallets         []*wallet.TronWallet
	mainWallet      wallet.TronWallet
	trxHolderWallet wallet.TronWallet
	targetAddress   *address.TronAddress
	repositories    *repositories.Repositories
	trxTokenID      uuid.UUID
}

func NewSweepingTask(sweepingSession *models.SweepingSession, wallets []*wallet.TronWallet, mainWallet wallet.TronWallet, trxHolderWallet wallet.TronWallet, targetAddress *address.TronAddress, repositories *repositories.Repositories, trxTokenID uuid.UUID) *SweepingTask {
	return &SweepingTask{
		sweepingSession: sweepingSession,
		wallets:         wallets,
		mainWallet:      mainWallet,
		trxHolderWallet: trxHolderWallet,
		targetAddress:   targetAddress,
		repositories:    repositories,
		trxTokenID:      trxTokenID,
	}
}

func (t *SweepingTask) Do(ctx context.Context) (retErr error) {
	if err := t.repositories.SweepingSession.UpdateSweepingSessionStatus(ctx, t.sweepingSession.ID, models.SweepingSessionStatusRunning); err != nil {
		return err
	}
	completed := false
	defer func() {
		if rec := recover(); rec != nil {
			retErr = fmt.Errorf("tron sweeping panic: %v", rec)
		}
		if !completed {
			_ = t.repositories.SweepingSession.UpdateSweepingSessionStatus(ctx, t.sweepingSession.ID, models.SweepingSessionStatusFailed)
		}
	}()

	token, err := t.repositories.Token.GetToken(ctx, &models.Token{ID: t.sweepingSession.TokenID})
	if err != nil {
		return err
	}

	var tokenAddress *address.TronAddress
	if token.ContractAddress != nil {
		tokenAddress, err = address.NewTronAddressFromBase58(*token.ContractAddress)
		if err != nil {
			return err
		}
	}

	trxHolderWallet := t.trxHolderWallet
	targetAddress := t.targetAddress
	// The destination is credited in the ledger (double-entry) only when it is the
	// main wallet we consolidate into; for an arbitrary external target the sweep
	// is recorded as a plain withdrawal (debit the source only) so we don't
	// fabricate a balance for an address we don't control.
	creditDestination := targetAddress.Equals(t.mainWallet.GetAddress())
	hadErrors := false
	for _, wallet := range t.wallets {
		if err := ctx.Err(); err != nil {
			return err
		}

		tokenBalance, err := t.repositories.Wallet.Balance(ctx, wallet.GetAddress().String(), token.ID)
		if err != nil {
			hadErrors = true
			if recordErr := t.recordFailedSweep(ctx, token.ID, wallet.GetAddress().String(), decimal.Zero, err); recordErr != nil {
				return recordErr
			}
			continue
		}
		if tokenBalance == nil || tokenBalance.LessThan(t.sweepingSession.MinAmountThreshold) {
			continue
		}

		if tokenAddress != nil {
			trxAmount, err := t.repositories.Wallet.Balance(ctx, trxHolderWallet.GetAddress().String(), t.trxTokenID)
			if err != nil {
				hadErrors = true
				if recordErr := t.recordFailedSweep(ctx, token.ID, wallet.GetAddress().String(), *tokenBalance, err); recordErr != nil {
					return recordErr
				}
				continue
			}
			if trxAmount == nil || !trxAmount.IsPositive() {
				hadErrors = true
				if recordErr := t.recordFailedSweep(ctx, token.ID, wallet.GetAddress().String(), *tokenBalance, errors.New("insufficient TRX for sweep fees")); recordErr != nil {
					return recordErr
				}
				continue
			}
			if trxHolderWallet.GetAddress().Equals(t.mainWallet.GetAddress()) {
				amount := trxAmount.Div(decimal.NewFromInt(2))
				trxAmount = &amount
			}
			if _, err := trxHolderWallet.Withdraw(wallet.GetAddress(), *trxAmount); err != nil {
				hadErrors = true
				if recordErr := t.recordFailedSweep(ctx, token.ID, wallet.GetAddress().String(), *tokenBalance, err); recordErr != nil {
					return recordErr
				}
				continue
			}
		}

		var withdrawalTxID string
		var fee decimal.Decimal
		if tokenAddress != nil {
			withdrawal, err := wallet.WithdrawTRC20(targetAddress, tokenAddress, *tokenBalance, token.Decimals)
			if err != nil {
				hadErrors = true
				if recordErr := t.recordFailedSweep(ctx, token.ID, wallet.GetAddress().String(), *tokenBalance, err); recordErr != nil {
					return recordErr
				}
				continue
			}
			withdrawalTxID = withdrawal.TransactionID
			fee = withdrawal.Fee
		} else {
			withdrawal, err := wallet.SweepNative(targetAddress)
			if err != nil {
				hadErrors = true
				if recordErr := t.recordFailedSweep(ctx, token.ID, wallet.GetAddress().String(), *tokenBalance, err); recordErr != nil {
					return recordErr
				}
				continue
			}
			withdrawalTxID = withdrawal.TransactionID
			fee = withdrawal.Fee
		}

		// Drop the swept-from wallet's balance. Consolidating into the main wallet
		// is a double-entry (debit source, credit main); an external target is a
		// single debit on the source (we don't fabricate a balance for an address
		// we don't control).
		var debitID uuid.UUID
		if creditDestination {
			debitID, err = t.repositories.Transaction.RecordInternalTransfer(ctx, token.ID, wallet.GetAddress().String(), targetAddress.String(), *tokenBalance, fee, withdrawalTxID)
		} else {
			debitID, err = t.repositories.Transaction.RecordWithdrawal(ctx, token.ID, wallet.GetAddress().String(), *tokenBalance, fee, withdrawalTxID)
		}
		if err != nil {
			return fmt.Errorf("record tron sweep %s: %w", withdrawalTxID, err)
		}

		if _, err := t.repositories.Sweep.CreateSweep(ctx, &models.Sweep{
			TransactionID:     debitID,
			SweepingSessionID: t.sweepingSession.ID,
			CreatedAt:         time.Now(),
		}); err != nil {
			return fmt.Errorf("create tron sweep record: %w", err)
		}
	}

	trxBalance, err := t.repositories.Wallet.Balance(ctx, trxHolderWallet.GetAddress().String(), t.trxTokenID)
	if err != nil {
		return err
	}
	if trxBalance != nil && trxBalance.IsPositive() && !trxHolderWallet.GetAddress().Equals(t.mainWallet.GetAddress()) {
		withdrawal, err := trxHolderWallet.SweepNative(t.mainWallet.GetAddress())
		if err != nil {
			return err
		}

		if _, err := t.repositories.Transaction.RecordInternalTransfer(ctx, t.trxTokenID, trxHolderWallet.GetAddress().String(), t.mainWallet.GetAddress().String(), *trxBalance, withdrawal.Fee, withdrawal.TransactionID); err != nil {
			return fmt.Errorf("record tron leftover sweep %s: %w", withdrawal.TransactionID, err)
		}
	}

	status := models.SweepingSessionStatusCompleted
	if hadErrors {
		status = models.SweepingSessionStatusFailed
	}
	if err := t.repositories.SweepingSession.UpdateSweepingSessionStatus(ctx, t.sweepingSession.ID, status); err != nil {
		return err
	}
	completed = true
	return nil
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
		return fmt.Errorf("create failed tron sweep transaction: %w", createErr)
	}
	if _, createErr := t.repositories.Sweep.CreateSweep(ctx, &models.Sweep{
		TransactionID:     transactionID,
		SweepingSessionID: t.sweepingSession.ID,
		ErrorMessage:      &errorMessage,
		CreatedAt:         time.Now(),
	}); createErr != nil {
		return fmt.Errorf("create failed tron sweep record: %w", createErr)
	}
	return nil
}
