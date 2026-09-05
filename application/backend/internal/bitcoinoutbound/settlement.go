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
	// ErrNothingToSettle is the ordinary idle outcome.
	ErrNothingToSettle = errors.New("no Bitcoin withdrawal is ready to settle")
	// ErrUnrecognisedSpend means the reserved coins were spent by a transaction
	// this system did not sign; an operator has to look.
	ErrUnrecognisedSpend = errors.New("Bitcoin reserved coins were spent by an unrecognised transaction")
)

// settlementCandidate is one withdrawal whose coins have been observed spent.
type settlementCandidate struct {
	WithdrawalID  uuid.UUID `gorm:"column:withdrawal_id"`
	ProjectID     uuid.UUID `gorm:"column:project_id"`
	BlockchainID  uuid.UUID `gorm:"column:blockchain_id"`
	ReservationID uuid.UUID `gorm:"column:reservation_id"`
	SpentByTxID   string    `gorm:"column:spent_by_txid"`
	DistinctTxIDs int       `gorm:"column:distinct_txids"`
	// SpendingChainTxID is the ingested row for the spend;
	// ck_withdrawals_confirmation_link requires a confirmed withdrawal to name one.
	SpendingChainTxID uuid.UUID `gorm:"column:spending_chain_tx_id"`
}

// SettleNext posts the ledger side of one settled Bitcoin withdrawal. It keys
// on the reservation, never on withdrawals.tx_hash: the hash is overwritten on
// every accepted broadcast and can name an attempt that cannot confirm, while
// the reservation's coins are spent exactly once, by whichever attempt landed.
func (s *Store) SettleNext(ctx context.Context, owner string) error {
	if s == nil || s.db == nil || ctx == nil || owner == "" {
		return ErrInvalidStore
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, err := claimSettlement(tx)
		if err != nil {
			return err
		}
		// More than one spender means something outside this lane spent part of the set.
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
		// The project must be able to see the transaction its money went into.
		if err := ensureWithdrawalVisibility(tx, candidate, now); err != nil {
			return err
		}
		// Link before posting: validate_project_asset_posting_reference reads the
		// transaction through withdrawal.chain_transaction_id. tx_hash is corrected
		// too: validate_withdrawal_confirmation_project_link requires it to match.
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
		if err := settleHolds(tx, candidate, feeSat, owner, now); err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'confirmed', completed_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'confirming'
		`, now, now, candidate.WithdrawalID)
		if result.Error != nil {
			return fmt.Errorf("confirm the Bitcoin withdrawal: %w", result.Error)
		}
		if result.RowsAffected != 1 {
			return ErrStateConflict
		}
		return nil
	})
}

// claimSettlement takes one withdrawal whose reservation is `consumed`, which
// canonical ingestion writes as it spends the coins. An aggregate takes no row
// lock, so two workers may pick the same reservation; the second loses in
// settleHolds, which locks the holds FOR UPDATE and finds none active.
func claimSettlement(tx *gorm.DB) (settlementCandidate, error) {
	var candidate settlementCandidate
	result := tx.Raw(`
		SELECT reservation.id AS reservation_id,
		       reservation.withdrawal_id,
		       reservation.project_id,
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
		 GROUP BY reservation.id, reservation.withdrawal_id,
		          reservation.project_id, reservation.blockchain_id
		 ORDER BY reservation.terminal_at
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

// intentFeeFor is the fee of the intent that landed, looked up by txid: after a
// fee bump it may be an earlier, cheaper attempt. No match is an unrecognised spend.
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

// ensureWithdrawalVisibility links the spending transaction to the project.
func ensureWithdrawalVisibility(
	tx *gorm.DB, candidate settlementCandidate, now time.Time,
) error {
	role := models.ProjectChainTransactionRole{
		ProjectID: candidate.ProjectID, ChainTransactionID: candidate.SpendingChainTxID,
		BlockchainID: candidate.BlockchainID,
		Role:         models.ProjectTransactionSourceWithdrawal, CreatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
		Omit(clause.Associations).Create(&role).Error; err != nil {
		return fmt.Errorf("link the Bitcoin withdrawal project role: %w", err)
	}
	var count int64
	if err := tx.Model(&models.ProjectChainTransactionRole{}).Where(
		"project_id = ? AND chain_transaction_id = ? AND blockchain_id = ? AND role = 'withdrawal'",
		candidate.ProjectID, candidate.SpendingChainTxID, candidate.BlockchainID,
	).Count(&count).Error; err != nil {
		return fmt.Errorf("verify the Bitcoin withdrawal project role: %w", err)
	}
	if count != 1 {
		return ErrStateConflict
	}
	return nil
}

// settleHolds converts every active ledger hold into a posting: principal at
// the held amount, network fee at what was actually paid.
func settleHolds(
	tx *gorm.DB,
	candidate settlementCandidate,
	feeSat int64,
	owner string,
	now time.Time,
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
		if hold.Purpose == "network_fee" {
			role = models.ProjectAssetPostingRoleNetworkFee
			// The fee that was actually paid, in the asset's own scale.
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
			ProjectID: candidate.ProjectID, BlockchainID: candidate.BlockchainID,
			ChainAssetID: hold.ChainAssetID,
			Direction:    models.ProjectAssetPostingDirectionDebit,
			Amount:       amount, RawAmount: amount.String(),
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
