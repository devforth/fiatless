package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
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

	feeSat, err := intentFeeFor(tx, candidate)
	if err != nil {
		return err
	}

	now, err := outbound.DatabaseTime(tx)
	if err != nil {
		return err
	}
	if err := outbound.LinkWithdrawalProjectRole(tx, "Bitcoin", candidate.WithdrawalID,
		candidate.SpendingChainTxID, candidate.BlockchainID, now); err != nil {
		return err
	}
	// Link before posting: the posting validator reads the tx through withdrawal.chain_transaction_id.
	// tx_hash is corrected to the landed tx: validate_withdrawal_confirmation_project_link requires a match.
	linked := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'confirming', chain_transaction_id = ?, tx_hash = ?,
		       updated_at = ?
		 WHERE id = ? AND status IN ('broadcast', 'confirming')
	`, candidate.SpendingChainTxID, candidate.SpentByTxID, now,
		candidate.WithdrawalID)
	if linked.Error != nil {
		return fmt.Errorf("link the Bitcoin withdrawal to its transaction: %w", linked.Error)
	}
	if linked.RowsAffected != 1 {
		return ErrStateConflict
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
	if err := settleHolds(tx, candidate, feeSat, owner, now, *delivered); err != nil {
		return err
	}
	statement := `
		UPDATE withdrawals
		   SET status = 'confirmed', completed_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'confirming'
	`
	arguments := []any{now, now, candidate.WithdrawalID}
	if !*delivered {
		statement = `
			UPDATE withdrawals
			   SET status = 'failed', failure_code = ?, failure_message = ?,
			       failure_retryable = FALSE, completed_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'confirming'
		`
		arguments = []any{outbound.ProtocolExecutionFailed, outbound.UndeliveredMessage(ruled), now, now,
			candidate.WithdrawalID}
	}
	result := tx.Exec(statement, arguments...)
	if result.Error != nil {
		return fmt.Errorf("finish the Bitcoin withdrawal: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrStateConflict
	}
	// The coins are spent, so a reorg case over another version of this payout can never see that version land.
	return outbound.SupersedeByProof(tx, candidate.WithdrawalID, owner, codeOtherVersionConfirmed)
}

const codeOtherVersionConfirmed = "bitcoin_other_version_confirmed"

// An aggregate takes no row lock: a second worker loses in settleHolds, which finds no active hold.
func claimSettlement(tx *gorm.DB) (settlementCandidate, error) {
	var candidate settlementCandidate
	result := tx.Raw(`
		SELECT reservation.id AS reservation_id,
		       reservation.withdrawal_id,
		       reservation.blockchain_id,
		       min(coin.spent_by_txid) AS spent_by_txid,
		       count(DISTINCT coin.spent_by_txid) AS distinct_txids,
		       min(spend_tx.id::text)::uuid AS spending_chain_tx_id
		  FROM bitcoin_utxo_reservations AS reservation
		  -- THE BINDING, and the whole reason migration 75 exists. A coin carries
		  -- the reservation it was spent under across the statement that marks it
		  -- spent — migration 41 forces that statement to clear the reservation
		  -- pointer, so without the carried copy nothing here could name the coins
		  -- of THIS reservation. Matching on the network instead gathered every
		  -- spent coin the deployment had ever made, so the distinct-txid guard
		  -- below counted chain-wide spends and refused every settlement after the
		  -- first.
		  JOIN bitcoin_utxos AS coin
		    ON coin.spent_by_reservation_id = reservation.id
		   AND coin.blockchain_id = reservation.blockchain_id
		  -- The spend must itself be an INGESTED transaction. Settling against a
		  -- hash with no canonical row would mean trusting the coin's
		  -- spent_by_txid alone, and the confirmation link exists precisely so a
		  -- withdrawal cannot be marked confirmed by anything but the scanner.
		  JOIN chain_transactions AS spend_tx
		    ON spend_tx.blockchain_id = reservation.blockchain_id
		   AND spend_tx.tx_hash = coin.spent_by_txid
		   AND spend_tx.state = 'confirmed'
		  JOIN withdrawals AS withdrawal
		    ON withdrawal.id = reservation.withdrawal_id
		   AND withdrawal.status IN ('broadcast', 'confirming')
		 WHERE reservation.status = 'consumed'
		   AND reservation.purpose = 'withdrawal'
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
func intentFeeFor(tx *gorm.DB, candidate settlementCandidate) (int64, error) {
	var row struct {
		FeeSat int64 `gorm:"column:fee_sat"`
	}
	result := tx.Raw(`
		SELECT fee_sat FROM bitcoin_transaction_intents
		 WHERE withdrawal_id = ? AND reservation_id = ? AND txid = ?
	`, candidate.WithdrawalID, candidate.ReservationID, candidate.SpentByTxID).Scan(&row)
	if result.Error != nil {
		return 0, fmt.Errorf("load the settled Bitcoin intent: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return 0, fmt.Errorf("%w: %s spent reservation %s",
			ErrUnrecognisedSpend, candidate.SpentByTxID, candidate.ReservationID)
	}
	return row.FeeSat, nil
}

// Principal posts at the held amount, the network fee at what was actually paid; undelivered, the principal goes back.
func settleHolds(
	tx *gorm.DB,
	candidate settlementCandidate,
	feeSat int64,
	owner string,
	now time.Time,
	delivered bool,
) error {
	var holds []struct {
		ID                    uuid.UUID `gorm:"column:id"`
		ProjectAssetAccountID uuid.UUID `gorm:"column:project_asset_account_id"`
		ChainAssetID          uuid.UUID `gorm:"column:chain_asset_id"`
		Purpose               string    `gorm:"column:purpose"`
		Amount                string    `gorm:"column:amount"`
		Decimals              int       `gorm:"column:decimals"`
	}
	if err := tx.Raw(`
		SELECT hold.id, hold.project_asset_account_id, hold.chain_asset_id,
		       hold.purpose, hold.amount::text AS amount, asset.decimals
		  FROM withdrawal_reservations AS hold
		  JOIN chain_assets AS asset ON asset.id = hold.chain_asset_id
		 WHERE hold.withdrawal_id = ? AND hold.status = 'active'
		 ORDER BY hold.purpose
		   FOR UPDATE OF hold
	`, candidate.WithdrawalID).Scan(&holds).Error; err != nil {
		return fmt.Errorf("lock the Bitcoin withdrawal holds: %w", err)
	}
	if len(holds) == 0 {
		return ErrStateConflict
	}

	for _, hold := range holds {
		amountText := hold.Amount
		role := models.ProjectAssetPostingRolePrincipal
		if !delivered && hold.Purpose != "network_fee" {
			released := tx.Exec(`
				UPDATE withdrawal_reservations
				   SET status = 'released', release_reason_code = ?, released_by = ?,
				       terminal_at = ?, updated_at = ?
				 WHERE id = ? AND status = 'active'
			`, outbound.ProtocolExecutionFailed, owner, now, now, hold.ID)
			if released.Error != nil {
				return fmt.Errorf("release the undelivered Bitcoin %s hold: %w", hold.Purpose, released.Error)
			}
			if released.RowsAffected != 1 {
				return ErrStateConflict
			}
			continue
		}
		if hold.Purpose == "network_fee" {
			role = models.ProjectAssetPostingRoleNetworkFee
			paid, err := ledger.ExactAmountFromAtomic(big.NewInt(feeSat), uint32(hold.Decimals))
			if err != nil {
				return fmt.Errorf("scale the settled Bitcoin fee: %w", err)
			}
			amountText = paid.String()
		}
		amount, err := ledger.ParseExactAmount(amountText)
		if err != nil || amount.IsZero() {
			return fmt.Errorf("invalid settled Bitcoin %s amount %q", hold.Purpose, amountText)
		}
		postingID := uuid.New()
		posting := models.ProjectAssetPosting{
			ID: postingID, ProjectAssetAccountID: hold.ProjectAssetAccountID,
			BlockchainID: candidate.BlockchainID, ChainAssetID: hold.ChainAssetID,
			Direction: models.ProjectAssetPostingDirectionDebit,
			Amount:    amount, RawAmount: amount.String(),
			Role: role, SourceType: models.ProjectAssetPostingSourceWithdrawalSettlement,
			WithdrawalID: &candidate.WithdrawalID, CreatedBy: owner,
			EffectiveAt: now, CreatedAt: now,
		}
		if err := tx.Omit(clause.Associations).Create(&posting).Error; err != nil {
			return fmt.Errorf("append the Bitcoin %s posting: %w", hold.Purpose, err)
		}
		result := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'consumed', settlement_posting_id = ?,
			       terminal_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'active'
		`, postingID, now, now, hold.ID)
		if result.Error != nil {
			return fmt.Errorf("consume the Bitcoin %s hold: %w", hold.Purpose, result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
	}
	return nil
}
