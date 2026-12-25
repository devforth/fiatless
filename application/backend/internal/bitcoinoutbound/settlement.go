package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrNothingToSettle   = errors.New("no Bitcoin withdrawal is ready to settle")
	ErrUnrecognisedSpend = errors.New("Bitcoin reserved coins were spent by an unrecognised transaction")
)

type settlementCandidate struct {
	WithdrawalID      uuid.UUID `gorm:"column:withdrawal_id"`
	BlockchainID      uuid.UUID `gorm:"column:blockchain_id"`
	ReservationID     uuid.UUID `gorm:"column:reservation_id"`
	SpentByTxID       string    `gorm:"column:spent_by_txid"`
	DistinctTxIDs     int       `gorm:"column:distinct_txids"`
	SpendingChainTxID uuid.UUID `gorm:"column:spending_chain_tx_id"`
}

// Keys on the reservation, never withdrawals.tx_hash: the hash names the latest accepted attempt,
// which may not be the one that landed; the coins are spent exactly once.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" {
		return ErrInvalidStore
	}
	// A payout says confirming from its version's inclusion until it settles at the depth.
	if err := s.lane.LinkIncluded(ctx); err != nil {
		return err
	}
	var refused error
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, err := claimSettlement(tx)
		if err != nil {
			return err
		}
		refused, err = outbound.SettleOrRecordRefusal(tx, candidate.WithdrawalID, func(tx *gorm.DB) error {
			return settleCandidate(tx, candidate, owner)
		})
		return err
	})
	if err != nil {
		return err
	}
	return refused
}

func settleCandidate(tx *gorm.DB, candidate settlementCandidate, owner string) error {
	if candidate.DistinctTxIDs != 1 {
		return fmt.Errorf(
			"%w: reservation %s coins were spent by %d different transactions",
			ErrUnrecognisedSpend, candidate.ReservationID, candidate.DistinctTxIDs)
	}

	fee, err := intentFeeFor(tx, candidate)
	if err != nil {
		return err
	}

	now, err := outbound.DatabaseTime(tx)
	if err != nil {
		return err
	}
	if err := outbound.LinkWithdrawalLedgerRole(tx, "Bitcoin", candidate.WithdrawalID,
		candidate.SpendingChainTxID, candidate.BlockchainID, now); err != nil {
		return err
	}
	if err := outbound.LinkConfirming(tx, candidate.WithdrawalID, candidate.SpendingChainTxID, candidate.SpentByTxID,
		false, now); err != nil {
		return fmt.Errorf("link the Bitcoin withdrawal to its transaction: %w", err)
	}
	// The schema's outcome: an output of the amount to the destination, or an operator's ruling where it has none.
	var delivered *bool
	var ruled bool
	if err := tx.Raw(`
		SELECT public.withdrawal_transaction_outcome(?, ?),
		       EXISTS (SELECT 1 FROM withdrawal_settlement_rulings WHERE withdrawal_id = ? AND chain_transaction_id = ?)`,
		candidate.WithdrawalID, candidate.SpendingChainTxID, candidate.WithdrawalID, candidate.SpendingChainTxID,
	).Row().Scan(&delivered, &ruled); err != nil {
		return fmt.Errorf("read the Bitcoin payout's outcome: %w", err)
	}
	if delivered == nil {
		return fmt.Errorf("%w: the Bitcoin payout's transaction has no outcome", ErrStateConflict)
	}
	holds, err := outbound.LockActiveHolds(tx, candidate.WithdrawalID)
	if err != nil {
		return fmt.Errorf("lock the Bitcoin withdrawal holds: %w", err)
	}
	if err := outbound.SettleHolds(tx, holds, outbound.Settlement{
		Lane: "Bitcoin", WithdrawalID: candidate.WithdrawalID, BlockchainID: candidate.BlockchainID,
		TransactionID: candidate.SpendingChainTxID, Delivered: *delivered, Fee: fee, Owner: owner, At: now,
	}); err != nil {
		return err
	}
	if err := outbound.FinishWithdrawal(tx, candidate.WithdrawalID, candidate.SpendingChainTxID, *delivered,
		outbound.UndeliveredMessage(ruled), now); err != nil {
		return fmt.Errorf("finish the Bitcoin withdrawal: %w", err)
	}
	return nil
}

// An aggregate takes no row lock: a second worker loses in SettleHolds, which finds no active hold.
func claimSettlement(tx *gorm.DB) (settlementCandidate, error) {
	var candidate settlementCandidate
	result := tx.Raw(`
		SELECT reservation.id AS reservation_id,
		       reservation.withdrawal_id,
		       reservation.blockchain_id,
		       min(spend_tx.tx_hash) AS spent_by_txid,
		       count(DISTINCT spend_tx.tx_hash) AS distinct_txids,
		       min(spend_tx.id::text)::uuid AS spending_chain_tx_id
		  FROM bitcoin_utxo_reservations AS reservation
		  -- THE BINDING. A coin carries the reservation it was spent under across the statement that marks it spent: the
		  -- schema forces that statement to clear the reservation pointer. It keeps its first spender when a reorg takes
		  -- that one and another version of the payout lands, so the payout's own versions are asked too.
		 CROSS JOIN LATERAL (
		       SELECT coin.spent_by_txid AS tx_hash FROM bitcoin_utxos AS coin
		        WHERE coin.spent_by_reservation_id = reservation.id
		        UNION
		       SELECT version.txid FROM bitcoin_transaction_intents AS version
		        WHERE version.reservation_id = reservation.id) AS spender
		  -- The spend must itself be an INGESTED transaction: nothing but the scanner may confirm a payout.
		 CROSS JOIN LATERAL (
		       SELECT landed.id, landed.tx_hash, landed.state FROM chain_transactions AS landed
		        WHERE landed.blockchain_id = reservation.blockchain_id AND landed.tx_hash = spender.tx_hash
		       OFFSET 0) AS spend_tx
		  JOIN withdrawals AS withdrawal
		    ON withdrawal.id = reservation.withdrawal_id
		   AND withdrawal.status IN ('broadcast', 'confirming')
		 WHERE reservation.status = 'consumed'
		   AND reservation.purpose = 'withdrawal'
		   AND spend_tx.state = 'confirmed'
		   AND EXISTS (
		       SELECT 1 FROM withdrawal_reservations AS hold
		        WHERE hold.withdrawal_id = reservation.withdrawal_id
		          AND hold.status = 'active'
		   )
		   AND ` + outbound.NotQuarantined + `
		 GROUP BY reservation.id, reservation.withdrawal_id,
		          reservation.blockchain_id, withdrawal.id
		 ORDER BY ` + outbound.RefusedLast + `, reservation.terminal_at
		 LIMIT 1
	`).Scan(&candidate)
	if result.Error != nil {
		return settlementCandidate{}, fmt.Errorf("claim a Bitcoin settlement: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return settlementCandidate{}, ErrNothingToSettle
	}
	return candidate, nil
}

// By txid: after a fee bump the landed intent may be an earlier, cheaper one.
func intentFeeFor(tx *gorm.DB, candidate settlementCandidate) (string, error) {
	var row struct {
		FeeSat   int64 `gorm:"column:fee_sat"`
		Decimals int   `gorm:"column:decimals"`
	}
	result := tx.Raw(`
		SELECT version.fee_sat, native.decimals
		  FROM bitcoin_transaction_intents AS version
		  JOIN chain_assets AS native ON native.blockchain_id = version.blockchain_id AND native.standard = 'native'
		 WHERE version.withdrawal_id = ? AND version.reservation_id = ? AND version.txid = ?
	`, candidate.WithdrawalID, candidate.ReservationID, candidate.SpentByTxID).Scan(&row)
	if result.Error != nil {
		return "", fmt.Errorf("load the settled Bitcoin intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return "", fmt.Errorf("%w: %s spent reservation %s",
			ErrUnrecognisedSpend, candidate.SpentByTxID, candidate.ReservationID)
	}
	fee, err := ledger.ExactAmountFromAtomic(big.NewInt(row.FeeSat), uint32(row.Decimals)) //nolint:gosec // G115: chain_assets holds 0..255
	if err != nil {
		return "", fmt.Errorf("scale the settled Bitcoin fee: %w", err)
	}
	return fee.String(), nil
}
