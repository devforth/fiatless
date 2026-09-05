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
		// These are accounting holds on the project's balance, not the coin
		// reservation — that one stays, and migration 42 refuses to release it.
		// A retry may legitimately hold a different amount, because a fee bump
		// changes the network-fee hold.
		ReleasePriorHoldsReason: "resigned_over_the_same_coins",
		ProviderID:              request.ProviderID,
	}, func(tx *gorm.DB, _ time.Time) (outbound.Signed, error) {
		execution, err := loadExecution(tx, lease)
		if err != nil {
			return outbound.Signed{}, err
		}
		// The treasury is what withdrawals spend. If the signer and the durable
		// signer binding disagree about which address that is, the coins we
		// select are not the coins we hold keys for — and the failure would only
		// surface at signing, after the holds were taken.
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
		// REUSE an existing hold before taking a new one.
		//
		// A rejected or lost broadcast leaves the coins reserved — migration 42
		// refuses to release a reservation whose transaction was signed, because
		// those bytes stay valid for as long as the inputs are unspent. So a
		// retry signs the SAME outpoints again, which the chain guarantees can
		// produce at most one confirmed transaction. Reserving a second, disjoint
		// set would produce two that could both confirm.
		reservation, err = bitcoinutxo.ActiveForWithdrawalTx(tx, lease.BlockchainID, withdrawalID)
		if err != nil {
			return outbound.Signed{}, err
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
				return outbound.Signed{}, priceErr
			}
			// The durable total and the re-priced one are the same sum reached
			// twice. A disagreement means the coin set moved under an active
			// reservation, which the schema should make impossible.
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

// insertBitcoinIntent writes the sidecar that binds the signed transaction to the
// exact coins it spends. Migration 42's trigger checks those numbers against the
// reservation, so a transaction that spends anything other than what was reserved
// is refused here rather than broadcast.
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
