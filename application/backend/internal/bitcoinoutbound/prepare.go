package bitcoinoutbound

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/ledger"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// PrepareSignedTransaction reserves coins, signs them, and records the evidence —
// all in one transaction.
//
// # Why it is one transaction
//
// The UTXO reservation, the ledger holds, the signed intent and the broadcast
// attempt are one fact: "this withdrawal is now committed to these specific
// coins". Splitting them leaves reachable states where coins are held by nothing,
// or an intent names a reservation that does not exist. Migration 42's trigger
// already refuses the second; making it one transaction removes the first as
// well, rather than adding a recovery path for it.
//
// # What is deliberately absent
//
// There is no expiration and no expiry sweep. A signed Bitcoin transaction stays
// valid for as long as its inputs are unspent, so time can never prove a
// non-send. The only proofs available are observational: the transaction appears
// on chain, or its inputs are spent by something else. Both come from canonical
// ingestion, and both are handled by settlement rather than here.
func (s *Store) PrepareSignedTransaction(
	ctx context.Context,
	lease Lease,
	signer Signer,
	request SigningRequest,
) (PreparedTransaction, error) {
	if s == nil || s.db == nil || ctx == nil || signer == nil {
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

	var prepared PreparedTransaction
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		execution, err := loadExecution(tx, lease)
		if err != nil {
			return err
		}
		// The treasury is what withdrawals spend. If the signer and the durable
		// signer binding disagree about which address that is, the coins we
		// select are not the coins we hold keys for — and the failure would only
		// surface at signing, after the holds were taken.
		if signer.TreasuryAddress() != execution.SourceAddress {
			return fmt.Errorf(
				"%w: signer treasury %q is not the network's bound signer %q",
				ErrNotAdmitted, signer.TreasuryAddress(), execution.SourceAddress)
		}
		recipientScript, err := signer.ScriptFor(execution.DestinationAddress)
		if err != nil {
			return fmt.Errorf("%w: destination address: %v", ErrSigningFailed, err)
		}
		changeScript, err := signer.ScriptFor(execution.SourceAddress)
		if err != nil {
			return fmt.Errorf("%w: change address: %v", ErrSigningFailed, err)
		}

		accounts, err := lockAccounts(tx, execution)
		if err != nil {
			return err
		}
		principalAccount, ok := accounts[execution.Lease.ChainAssetID]
		if !ok {
			return errors.New("active project principal asset account is unavailable")
		}
		feeAccount, ok := accounts[execution.NativeChainAssetID]
		if !ok {
			return errors.New("active project native fee account is unavailable")
		}

		withdrawalID := execution.Lease.WithdrawalID
		// REUSE an existing hold before taking a new one.
		//
		// A rejected or lost broadcast leaves the coins reserved — migration 42
		// refuses to release a reservation whose transaction was signed, because
		// those bytes stay valid for as long as the inputs are unspent. So a
		// retry signs the SAME outpoints again, which the chain guarantees can
		// produce at most one confirmed transaction. Reserving a second, disjoint
		// set would produce two that could both confirm.
		reservation, err := bitcoinutxo.ActiveForWithdrawalTx(
			tx, execution.Lease.BlockchainID, withdrawalID)
		if err != nil {
			return err
		}
		if reservation != nil {
			// Re-price the SAME coins at the current rate. The fee may legitimately
			// have changed — that is what a fee bump is — but the coins may not,
			// because it is the shared outpoints that make the old transaction and
			// the new one mutually exclusive on chain.
			priced, priceErr := bitcoinutxo.Price(reservation.Coins, bitcoinutxo.SelectionRequest{
				TargetSat:       execution.AmountSat,
				RecipientScript: recipientScript, ChangeScript: changeScript,
				FeeRateSatPerVByte: request.FeeRateSatPerVByte,
			})
			if priceErr != nil {
				return priceErr
			}
			// The durable total and the re-priced one are the same sum reached
			// twice. A disagreement means the coin set moved under an active
			// reservation, which the schema should make impossible.
			if priced.InputSat != reservation.ReservedSat {
				return fmt.Errorf(
					"%w: reservation %s holds %d sat but its coins sum to %d",
					ErrSigningFailed, reservation.ID, reservation.ReservedSat, priced.InputSat)
			}
			reservation.FeeSat, reservation.ChangeSat = priced.FeeSat, priced.ChangeSat
		} else {
			reservation, err = bitcoinutxo.ReserveTx(tx, bitcoinutxo.ReserveRequest{
				BlockchainID:    execution.Lease.BlockchainID,
				ProjectID:       execution.Lease.ProjectID,
				Purpose:         bitcoinutxo.PurposeWithdrawal,
				WithdrawalID:    &withdrawalID,
				TargetSat:       execution.AmountSat,
				RecipientScript: recipientScript, ChangeScript: changeScript,
				FeeRateSatPerVByte: request.FeeRateSatPerVByte,
				SourceAddresses:    []string{execution.SourceAddress},
				Owner:              execution.Lease.Owner,
				LeaseDuration:      request.CoinLeaseDuration,
			})
			if err != nil {
				return err
			}
		}

		signed, err := signer.SignReserved(SigningPlan{
			Coins:           reservation.Coins,
			RecipientScript: recipientScript, RecipientSat: execution.AmountSat,
			ChangeScript: changeScript, ChangeSat: reservation.ChangeSat,
		})
		if err != nil {
			return fmt.Errorf("%w: %v", ErrSigningFailed, err)
		}
		// The fee the signer measured on the transaction it BUILT, against the
		// fee the selector priced.
		//
		// Be precise about what this catches and what it does not. It catches a
		// signer that dropped, added or altered an output — the outputs are the
		// only thing that can move between pricing and building. It does NOT
		// independently confirm the rate or the size: both routes compute
		// inputs minus outputs, and signed.VSize comes from the same
		// txsize.TransactionVBytes the selector used, so a wrong rate or a wrong
		// size passes here and is caught only by migration 42's relay-floor CHECK.
		//
		// An input-total comparison was here too and has been removed: on both
		// paths each side sums the same []Candidate slice in the same process, so
		// it could never fire. The real input-total cross-check is durable and
		// happens above, against the reservation row's own reserved_amount_sat.
		if signed.FeeSat != reservation.FeeSat {
			return fmt.Errorf(
				"%w: signer computed a %d sat fee but the reservation holds %d",
				ErrSigningFailed, signed.FeeSat, reservation.FeeSat)
		}

		now, err := databaseTime(tx)
		if err != nil {
			return err
		}
		principal, err := ledger.ParseExactAmount(execution.Amount)
		if err != nil {
			return errors.New("invalid durable Bitcoin withdrawal principal")
		}
		fee, err := ledger.ExactAmountFromAtomic(
			big.NewInt(reservation.FeeSat), uint32(execution.NativeDecimals))
		if err != nil || fee.IsZero() {
			return errors.New("invalid durable Bitcoin network fee")
		}

		prepared = PreparedTransaction{
			WithdrawalID: withdrawalID, WithdrawalFencingToken: execution.Lease.FencingToken,
			SignedTransactionIntentID: uuid.New(),
			BroadcastAttemptID:        uuid.New(), BroadcastAttemptToken: uuid.New(),
			PrincipalReservationID: uuid.New(), FeeReservationID: uuid.New(),
			CoinReservationID: reservation.ID,
			TxID:              signed.TxID, FeeSat: reservation.FeeSat,
			signedBytes: signed.Wire,
		}

		// Release the previous attempt's LEDGER holds before taking this one's.
		//
		// These are accounting holds on the project's balance, not the coin
		// reservation — that one stays, and migration 42 refuses to release it.
		// A retry may legitimately hold a different amount, because a fee bump
		// changes the network-fee hold, and uq_withdrawal_reservations_active
		// permits only one active hold per purpose. Releasing and re-taking
		// inside this transaction means the balance is never actually spendable
		// to anyone else in between.
		if err := releasePriorLedgerHolds(tx, execution); err != nil {
			return err
		}
		if err := insertLedgerHold(tx, prepared.PrincipalReservationID, execution,
			principalAccount, "principal", execution.Lease.ChainAssetID, principal); err != nil {
			return err
		}
		if err := insertLedgerHold(tx, prepared.FeeReservationID, execution,
			feeAccount, "network_fee", execution.NativeChainAssetID, fee); err != nil {
			return err
		}
		if err := insertSignedIntent(tx, prepared, execution, signed, now); err != nil {
			return err
		}
		if err := insertBitcoinIntent(
			tx, prepared, execution, reservation, signed,
			recipientScript, changeScript, request.FeeRateSatPerVByte); err != nil {
			return err
		}
		return insertBroadcastAttempt(tx, prepared, execution, request.ProviderID, now)
	})
	if err != nil {
		return PreparedTransaction{}, err
	}
	return prepared, nil
}

func lockAccounts(tx *gorm.DB, execution Execution) (map[uuid.UUID]uuid.UUID, error) {
	type accountRow struct {
		ID           uuid.UUID `gorm:"column:id"`
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
	}
	var rows []accountRow
	// On Bitcoin the principal and the fee are the same asset, so this is
	// normally one row. The shape is kept identical to the other chains so the
	// accounting reads the same everywhere rather than being a special case.
	assetIDs := []uuid.UUID{execution.Lease.ChainAssetID}
	if execution.NativeChainAssetID != execution.Lease.ChainAssetID {
		assetIDs = append(assetIDs, execution.NativeChainAssetID)
	}
	if err := tx.Raw(`
		SELECT id, chain_asset_id
		  FROM project_asset_accounts
		 WHERE project_id = ? AND blockchain_id = ? AND chain_asset_id IN ?
		   AND status = 'active' AND status_reason_code IS NULL
		 ORDER BY id
		 FOR UPDATE
	`, execution.Lease.ProjectID, execution.Lease.BlockchainID, assetIDs).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("lock Bitcoin project asset accounts: %w", err)
	}
	accounts := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, row := range rows {
		accounts[row.ChainAssetID] = row.ID
	}
	return accounts, nil
}

// insertLedgerHold reserves against the PROJECT's balance. It is a different hold
// from the UTXO reservation: one says which coins are committed on chain, this
// says how much of the project's recorded balance is spoken for.
func insertLedgerHold(
	tx *gorm.DB,
	id uuid.UUID,
	execution Execution,
	accountID uuid.UUID,
	purpose string,
	assetID uuid.UUID,
	amount ledger.ExactAmount,
) error {
	result := tx.Exec(`
		INSERT INTO withdrawal_reservations (
			id, withdrawal_id, project_asset_account_id, project_id,
			blockchain_id, chain_asset_id, purpose, generation,
			amount, raw_amount, status, withdrawal_fencing_token,
			reservation_token, reserved_by
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'active', ?, ?, ?)
	`, id, execution.Lease.WithdrawalID, accountID, execution.Lease.ProjectID,
		execution.Lease.BlockchainID, assetID, purpose, execution.Lease.AttemptCount,
		amount.String(), amount.String(), execution.Lease.FencingToken,
		uuid.New(), execution.Lease.Owner)
	if result.Error != nil {
		return fmt.Errorf("persist Bitcoin %s reservation: %w", purpose, result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("persist Bitcoin %s reservation: no row inserted", purpose)
	}
	return nil
}

// releasePriorLedgerHolds clears any active hold left by an earlier attempt. On
// a first attempt it matches nothing, which is why it is unconditional.
func releasePriorLedgerHolds(tx *gorm.DB, execution Execution) error {
	return tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'released',
		       release_reason_code = 'resigned_over_the_same_coins',
		       released_by = ?, terminal_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE withdrawal_id = ? AND status = 'active'
	`, execution.Lease.Owner, execution.Lease.WithdrawalID).Error
}

func insertSignedIntent(
	tx *gorm.DB,
	prepared PreparedTransaction,
	execution Execution,
	signed SignedTransaction,
	signedAt time.Time,
) error {
	identity, err := json.Marshal(map[string]any{
		"kind":           "bitcoin_raw_transaction",
		"reservation_id": prepared.CoinReservationID.String(),
		"vsize":          signed.VSize,
	})
	if err != nil {
		return errors.New("encode signed Bitcoin protocol identity")
	}
	digest := sha256.Sum256(signed.Wire)
	result := tx.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, serializer, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'bitcoin', ?::jsonb, ?, ?, ?,
			?, ?, ?, ?, ?)
	`, prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.ProjectID, execution.Lease.BlockchainID,
		execution.Lease.ChainAssetID, execution.Lease.AttemptCount,
		execution.Lease.FencingToken, string(identity), signed.TxID,
		signed.Wire, digest[:], serializer,
		"local-chain-signer-binding-v1:"+execution.Lease.BlockchainID.String(),
		signerKeyVersion, execution.Lease.Owner, signedAt)
	if result.Error != nil {
		return fmt.Errorf("persist signed Bitcoin intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist signed Bitcoin intent: no row inserted")
	}
	return nil
}

// insertBitcoinIntent writes the sidecar that binds the signed transaction to the
// exact coins it spends. Migration 42's trigger checks those numbers against the
// reservation, so a transaction that spends anything other than what was reserved
// is refused here rather than broadcast.
func insertBitcoinIntent(
	tx *gorm.DB,
	prepared PreparedTransaction,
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

// insertBroadcastAttempt opens the send record for this signing.
//
// The attempt number is 1 and stays 1: migration 12 requires an attempt to carry
// its intent's fencing token, and a re-claim increments that — so every signing
// generation gets its own intent and its own single attempt. Re-sending the
// bytes of an earlier one is RecoverStrandedSend's job, and it completes the
// attempt that already exists rather than opening a second.
func insertBroadcastAttempt(
	tx *gorm.DB,
	prepared PreparedTransaction,
	execution Execution,
	providerID string,
	startedAt time.Time,
) error {
	result := tx.Exec(`
		INSERT INTO outbound_broadcast_attempts (
			id, attempt_token, signed_transaction_intent_id, withdrawal_id,
			blockchain_id, withdrawal_fencing_token, attempt_number,
			provider, status, safe_context, worker_id, started_at
		) VALUES (?, ?, ?, ?, ?, ?, 1, ?, 'started',
			'{"exact_persisted_bytes":true,"phase":"initial_send"}'::jsonb, ?, ?)
	`, prepared.BroadcastAttemptID, prepared.BroadcastAttemptToken,
		prepared.SignedTransactionIntentID, execution.Lease.WithdrawalID,
		execution.Lease.BlockchainID, execution.Lease.FencingToken,
		providerID, execution.Lease.Owner, startedAt)
	if result.Error != nil {
		return fmt.Errorf("persist Bitcoin broadcast attempt: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("persist Bitcoin broadcast attempt: no row inserted")
	}
	return nil
}

func databaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read database time: %w", err)
	}
	return now.UTC(), nil
}

// satoshisFromAtomic converts the durable atomic-integer string into an int64.
//
// It refuses anything that does not fit rather than truncating: a truncated
// amount is a payment for the wrong sum, and it would look like a valid one.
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
