package bitcoinoutbound

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/ledger"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// One transaction, so coins are never held by nothing. No expiry: time never proves a Bitcoin non-send.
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
	// The lane keys holds and intent by the lease's attempt count, which a refund repeats; the fence never repeats.
	generation := lease
	generation.AttemptCount = lease.FencingToken
	prepared, err := s.lane.Prepare(ctx, generation, outbound.PrepareOptions{
		// Ledger holds only; the coin reservation stays.
		ReleasePriorHoldsReason: "resigned_over_the_same_coins",
		ProviderID:              request.ProviderID,
	}, func(tx *gorm.DB, _ time.Time) (outbound.Signed, error) {
		execution, err := loadExecution(tx, lease)
		if err != nil {
			return outbound.Signed{}, err
		}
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
		heldFeeSat := int64(0)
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
			if priced.InputSat != reservation.ReservedSat {
				return outbound.Signed{}, fmt.Errorf(
					"%w: reservation %s holds %d sat but its coins sum to %d",
					ErrSigningFailed, reservation.ID, reservation.ReservedSat, priced.InputSat)
			}
			reservation.FeeSat, reservation.ChangeSat = priced.FeeSat, priced.ChangeSat
			// Any version over these coins may be the one that lands, so the hold covers the dearest.
			var signedAlready bool
			if err := tx.Raw(`
				SELECT COALESCE(max(fee_sat), 0), COALESCE(bool_or(fee_sat = ?), FALSE)
				  FROM bitcoin_transaction_intents
				 WHERE withdrawal_id = ? AND reservation_id = ?
			`, priced.FeeSat, withdrawalID, reservation.ID).Row().Scan(&heldFeeSat, &signedAlready); err != nil {
				return outbound.Signed{}, fmt.Errorf("read the fees signed over these coins: %w", err)
			}
			// The same coins at the same fee sign the same bytes, and those are stored already.
			if signedAlready {
				return outbound.Signed{}, errSignedAlready
			}
		} else {
			reservation, err = bitcoinutxo.ReserveTx(tx, bitcoinutxo.ReserveRequest{
				BlockchainID:    lease.BlockchainID,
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
		// Catches a signer that changed an output; the relay-floor CHECK covers rate and size.
		if signed.FeeSat != reservation.FeeSat {
			return outbound.Signed{}, fmt.Errorf(
				"%w: signer computed a %d sat fee but the reservation holds %d",
				ErrSigningFailed, signed.FeeSat, reservation.FeeSat)
		}
		// A refusal rolls back the coins this claim reserved: nothing signed is left to wait for.
		if request.DryRun != nil {
			coins := make([]uuid.UUID, 0, len(reservation.Coins))
			for _, coin := range reservation.Coins {
				coins = append(coins, coin.ID)
			}
			if err := request.DryRun(ctx, signed.Wire, coins); err != nil {
				return outbound.Signed{}, err
			}
		}

		principal, err := ledger.ParseExactAmount(execution.Amount)
		if err != nil {
			return outbound.Signed{}, errors.New("invalid durable Bitcoin withdrawal principal")
		}
		fee, err := ledger.ExactAmountFromAtomic(
			big.NewInt(max(heldFeeSat, reservation.FeeSat)), uint32(execution.NativeDecimals))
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

var errSignedAlready = errors.New("these coins at this fee are signed already")

// Signs anew only above every rate these coins were signed at, and only a fee no version holds and both the coins
// and the ledger can pay; otherwise the dearest version goes out again byte for byte.
func (s *Store) PrepareSend(
	ctx context.Context, lease Lease, signer *TreasurySigner, request SigningRequest,
) (PreparedTransaction, error) {
	if s == nil || s.db == nil || ctx == nil {
		return PreparedTransaction{}, ErrInvalidStore
	}
	var topRate sql.NullInt64
	if err := s.db.WithContext(ctx).Raw(`
		SELECT max(fee_rate_sat_per_vbyte) FROM bitcoin_transaction_intents WHERE withdrawal_id = ?
	`, lease.WithdrawalID).Row().Scan(&topRate); err != nil {
		return PreparedTransaction{}, fmt.Errorf("read the rates this Bitcoin payout was signed at: %w", err)
	}
	if !topRate.Valid {
		return s.PrepareSignedTransaction(ctx, lease, signer, request)
	}
	if request.FeeRateSatPerVByte > topRate.Int64 {
		prepared, err := s.PrepareSignedTransaction(ctx, lease, signer, request)
		// A dearer version the node will not take yet, or at all, leaves the one it was given before.
		var refused nodeRefused
		if !errors.Is(err, errSignedAlready) && !errors.Is(err, bitcoinutxo.ErrInsufficientFunds) &&
			!outbound.IsInsufficientBalance(err) && !errors.Is(err, errNotNow) && !errors.As(err, &refused) {
			return prepared, err
		}
	}
	return s.PrepareResend(ctx, lease, request.ProviderID)
}

// Opens a send of the dearest version this payout signed, under the live claim: no hold or intent changes.
func (s *Store) PrepareResend(ctx context.Context, lease Lease, providerID string) (PreparedTransaction, error) {
	if s == nil || s.db == nil || ctx == nil || strings.TrimSpace(providerID) == "" {
		return PreparedTransaction{}, ErrInvalidStore
	}
	var prepared PreparedTransaction
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// As for a signing: a payout the ledger no longer covers is not paid.
		if err := outbound.CheckLedger(tx, lease.WithdrawalID, nil); err != nil {
			return err
		}
		var version struct {
			IntentID      uuid.UUID `gorm:"column:intent_id"`
			ReservationID uuid.UUID `gorm:"column:reservation_id"`
			TxID          string    `gorm:"column:txid"`
			FeeSat        int64     `gorm:"column:fee_sat"`
			Wire          []byte    `gorm:"column:signed_transaction_bytes"`
			Digest        []byte    `gorm:"column:signed_transaction_sha256"`
			Number        int64     `gorm:"column:attempt_number"`
		}
		result := tx.Raw(`
			SELECT version.signed_transaction_intent_id AS intent_id, version.reservation_id, version.txid,
			       version.fee_sat, signed.signed_transaction_bytes, signed.signed_transaction_sha256,
			       COALESCE((SELECT max(sent.attempt_number) FROM outbound_broadcast_attempts AS sent
			                  WHERE sent.signed_transaction_intent_id = signed.id), 0) + 1 AS attempt_number
			  FROM bitcoin_transaction_intents AS version
			  JOIN signed_transaction_intents AS signed ON signed.id = version.signed_transaction_intent_id
			 WHERE version.withdrawal_id = ? AND version.blockchain_id = ?
			 ORDER BY version.fee_sat DESC, signed.signing_generation DESC
			 LIMIT 1
		`, lease.WithdrawalID, lease.BlockchainID).Scan(&version)
		if result.Error != nil {
			return fmt.Errorf("load the Bitcoin payout's dearest version: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("%w: the Bitcoin payout has no signed version to send again", ErrSigningFailed)
		}
		// The bytes come back out of the database here, so the digest is checked.
		if digest := sha256.Sum256(version.Wire); !bytes.Equal(digest[:], version.Digest) {
			return fmt.Errorf("%w: stored Bitcoin transaction %s does not match its recorded digest",
				ErrStateConflict, version.IntentID)
		}
		attemptID, attemptToken := uuid.New(), uuid.New()
		if err := tx.Exec(`
			INSERT INTO outbound_broadcast_attempts (
				id, attempt_token, signed_transaction_intent_id, withdrawal_id,
				blockchain_id, withdrawal_fencing_token, attempt_number,
				provider, status, safe_context, worker_id, started_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'started',
				'{"exact_persisted_bytes":true,"phase":"resend"}'::jsonb, ?, clock_timestamp())
		`, attemptID, attemptToken, version.IntentID, lease.WithdrawalID, lease.BlockchainID,
			lease.FencingToken, version.Number, providerID, lease.Owner).Error; err != nil {
			return fmt.Errorf("open the Bitcoin re-send attempt: %w", err)
		}
		prepared = PreparedTransaction{
			Prepared: outbound.PreparedFrom(lease.WithdrawalID, lease.FencingToken, version.IntentID,
				attemptID, attemptToken, version.TxID, version.Wire),
			CoinReservationID: version.ReservationID, TxID: version.TxID, FeeSat: version.FeeSat,
		}
		return nil
	})
	if err != nil {
		return PreparedTransaction{}, err
	}
	return prepared, nil
}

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
			signed_transaction_intent_id, withdrawal_id, blockchain_id,
			reservation_id, txid, input_count, input_total_sat, recipient_sat,
			change_sat, fee_sat, recipient_script, change_script,
			fee_rate_sat_per_vbyte, estimated_vsize
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.BlockchainID,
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
