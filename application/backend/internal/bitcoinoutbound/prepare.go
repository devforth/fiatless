package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/ledger"
	"fiatless/internal/outbound"

	"gorm.io/gorm"
)

// PrepareSignedTransaction reserves coins, signs them, and records the evidence
// in one transaction, so no state exists where coins are held by nothing. There
// is no expiration: time never proves a Bitcoin non-send; settlement observes.
func (s *Store) PrepareSignedTransaction(
	ctx context.Context,
	lease Lease,
	signer *TreasurySigner,
	request SigningRequest,
) (PreparedTransaction, error) {
	if s == nil || s.lane == nil || ctx == nil || signer == nil {
		return PreparedTransaction{}, ErrInvalidStore
	}
	if request.FeeRateSatPerVByte <= 0 {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: a positive fee rate is required", ErrInvalidStore)
	}
	if request.CoinLeaseDuration <= 0 {
		return PreparedTransaction{}, fmt.Errorf(
			"%w: a positive coin lease duration is required", ErrInvalidStore)
	}

	var (
		reservation *bitcoinutxo.Reservation
		signed      SignedTransaction
	)
	prepared, err := s.lane.Prepare(ctx, lease, outbound.PrepareOptions{
		// Ledger holds only; the coin reservation stays.
		ReleasePriorHoldsReason: "resigned_over_the_same_coins",
		ProviderID:              request.ProviderID,
	}, func(tx *gorm.DB, _ time.Time) (outbound.Signed, error) {
		execution, err := loadExecution(tx, lease)
		if err != nil {
			return outbound.Signed{}, err
		}
		// The coins selected must be the coins we hold keys for.
		if signer.TreasuryAddress() != execution.SourceAddress {
			return outbound.Signed{}, fmt.Errorf(
				"%w: signer treasury %q is not the network's bound signer %q",
				ErrNotAdmitted, signer.TreasuryAddress(), execution.SourceAddress)
		}
		recipientScript, err := signer.ScriptFor(execution.DestinationAddress)
		if err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: destination address: %v", ErrSigningFailed, err)
		}
		changeScript, err := signer.ScriptFor(execution.SourceAddress)
		if err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: change address: %v", ErrSigningFailed, err)
		}
		accounts, err := outbound.LockAccounts(tx, lease, execution.NativeChainAssetID)
		if err != nil {
			return outbound.Signed{}, err
		}

		withdrawalID := lease.WithdrawalID
		// Reuse an existing hold: a retry must spend the same outpoints.
		reservation, err = bitcoinutxo.ActiveForWithdrawalTx(tx, lease.BlockchainID, withdrawalID)
		if err != nil {
			return outbound.Signed{}, err
		}
		if reservation != nil {
			// Re-price the same coins: the fee may change, the coins may not.
			priced, priceErr := bitcoinutxo.Price(reservation.Coins, bitcoinutxo.SelectionRequest{
				TargetSat:       execution.AmountSat,
				RecipientScript: recipientScript, ChangeScript: changeScript,
				FeeRateSatPerVByte: request.FeeRateSatPerVByte,
			})
			if priceErr != nil {
				return outbound.Signed{}, priceErr
			}
			// A disagreement means the coin set moved under an active reservation.
			if priced.InputSat != reservation.ReservedSat {
				return outbound.Signed{}, fmt.Errorf(
					"%w: reservation %s holds %d sat but its coins sum to %d",
					ErrSigningFailed, reservation.ID, reservation.ReservedSat, priced.InputSat)
			}
			reservation.FeeSat, reservation.ChangeSat = priced.FeeSat, priced.ChangeSat
		} else {
			reservation, err = bitcoinutxo.ReserveTx(tx, bitcoinutxo.ReserveRequest{
				BlockchainID:    lease.BlockchainID,
				ProjectID:       lease.ProjectID,
				Purpose:         bitcoinutxo.PurposeWithdrawal,
				WithdrawalID:    &withdrawalID,
				TargetSat:       execution.AmountSat,
				RecipientScript: recipientScript, ChangeScript: changeScript,
				FeeRateSatPerVByte: request.FeeRateSatPerVByte,
				SourceAddresses:    []string{execution.SourceAddress},
				Owner:              lease.Owner,
				LeaseDuration:      request.CoinLeaseDuration,
			})
			if err != nil {
				return outbound.Signed{}, err
			}
		}

		signed, err = signer.SignReserved(SigningPlan{
			Coins:           reservation.Coins,
			RecipientScript: recipientScript, RecipientSat: execution.AmountSat,
			ChangeScript: changeScript, ChangeSat: reservation.ChangeSat,
		})
		if err != nil {
			return outbound.Signed{}, fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}
		// Catches a signer that dropped, added or altered an output. It does not
		// confirm the rate or the size (both routes share txsize.TransactionVBytes);
		// ck_bitcoin_transaction_intents_relay_floor does.
		if signed.FeeSat != reservation.FeeSat {
			return outbound.Signed{}, fmt.Errorf(
				"%w: signer computed a %d sat fee but the reservation holds %d",
				ErrSigningFailed, signed.FeeSat, reservation.FeeSat)
		}

		principal, err := ledger.ParseExactAmount(execution.Amount)
		if err != nil {
			return outbound.Signed{}, errors.New("invalid durable Bitcoin withdrawal principal")
		}
		fee, err := ledger.ExactAmountFromAtomic(
			big.NewInt(reservation.FeeSat), uint32(execution.NativeDecimals))
		if err != nil || fee.IsZero() {
			return outbound.Signed{}, errors.New("invalid durable Bitcoin network fee")
		}
		principalHold, feeHold, err := outbound.HoldsFor(
			accounts, lease, principal, execution.NativeChainAssetID, fee)
		if err != nil {
			return outbound.Signed{}, err
		}
		return outbound.Signed{
			Wire: signed.Wire, TxHash: signed.TxID,
			Identity: map[string]any{
				"kind":           "bitcoin_raw_transaction",
				"reservation_id": reservation.ID.String(),
				"vsize":          signed.VSize,
			},
			Principal: principalHold, Fee: feeHold,
			Sidecar: func(tx *gorm.DB, prepared outbound.Prepared) error {
				return insertBitcoinIntent(
					tx, prepared, execution, reservation, signed,
					recipientScript, changeScript, request.FeeRateSatPerVByte)
			},
		}, nil
	})
	if err != nil {
		return PreparedTransaction{}, err
	}
	return PreparedTransaction{
		Prepared: prepared, CoinReservationID: reservation.ID,
		TxID: signed.TxID, FeeSat: reservation.FeeSat,
	}, nil
}

// insertBitcoinIntent binds the signed transaction to the exact coins it spends;
// validate_new_bitcoin_transaction_intent checks it against the reservation.
func insertBitcoinIntent(
	tx *gorm.DB,
	prepared outbound.Prepared,
	execution Execution,
	reservation *bitcoinutxo.Reservation,
	signed SignedTransaction,
	recipientScript, changeScript []byte,
	feeRate int64,
) error {
	var change any
	if reservation.ChangeSat > 0 {
		change = changeScript
	}
	result := tx.Exec(`
		INSERT INTO bitcoin_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, project_id, blockchain_id,
			reservation_id, txid, input_count, input_total_sat, recipient_sat,
			change_sat, fee_sat, recipient_script, change_script,
			fee_rate_sat_per_vbyte, estimated_vsize
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.ProjectID, execution.Lease.BlockchainID,
		reservation.ID, signed.TxID, len(reservation.Coins), reservation.ReservedSat,
		execution.AmountSat, reservation.ChangeSat, reservation.FeeSat,
		recipientScript, change, feeRate, signed.VSize)
	if result.Error != nil {
		return fmt.Errorf("persist Bitcoin transaction intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist Bitcoin transaction intent: no row inserted")
	}
	return nil
}

// satoshisFromAtomic refuses anything that does not fit rather than truncating.
func satoshisFromAtomic(atomic string) (int64, error) {
	value, ok := new(big.Int).SetString(atomic, 10)
	if !ok {
		return 0, fmt.Errorf("invalid durable Bitcoin atomic amount %q", atomic)
	}
	if !value.IsInt64() || value.Sign() <= 0 {
		return 0, fmt.Errorf("Bitcoin withdrawal amount %s is not a usable satoshi count", atomic)
	}
	return value.Int64(), nil
}
