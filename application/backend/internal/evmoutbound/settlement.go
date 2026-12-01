package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/dbclock"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrNoCanonicalWithdrawal       = errors.New("no EVM withdrawal requires canonical settlement")
	ErrCanonicalSettlementConflict = errors.New("EVM withdrawal canonical settlement evidence conflicts")
)

// Settled is true only once the principal and fee holds are terminal; a detected tx may be linked earlier.
type CanonicalSettlementResult struct {
	WithdrawalID       uuid.UUID
	ChainTransactionID uuid.UUID
	Status             models.WithdrawalStatus
	Linked             bool
	Settled            bool
}

// Never queries a node or trusts an indexer. An empty allowlist is invalid, never "all networks".
func (s *Store) ProcessNextCanonicalWithdrawalForNetworks(
	ctx context.Context,
	workerID string,
	networkIDs []uuid.UUID,
) (CanonicalSettlementResult, error) {
	allowed, err := normalizeReconciliationNetworkAllowlist(networkIDs)
	if err != nil {
		return CanonicalSettlementResult{}, ErrCanonicalSettlementConflict
	}
	return s.processNextCanonicalWithdrawal(ctx, workerID, allowed)
}

func (s *Store) processNextCanonicalWithdrawal(
	ctx context.Context,
	workerID string,
	networkIDs []uuid.UUID,
) (CanonicalSettlementResult, error) {
	workerID = strings.TrimSpace(workerID)
	if s == nil || s.db == nil || workerID == "" || len(workerID) > 255 {
		return CanonicalSettlementResult{}, ErrCanonicalSettlementConflict
	}
	var (
		result  CanonicalSettlementResult
		refused error
	)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, err := lockNextCanonicalWithdrawal(tx, networkIDs)
		if err != nil {
			return err
		}
		refused, err = outbound.SettleOrRecordRefusal(tx, candidate.WithdrawalID, func(tx *gorm.DB) error {
			settled, err := settleCanonicalWithdrawal(tx, candidate, workerID)
			result = settled
			return err
		})
		return err
	})
	if err != nil {
		return CanonicalSettlementResult{}, err
	}
	if refused != nil {
		return CanonicalSettlementResult{}, refused
	}
	return result, nil
}

func settleCanonicalWithdrawal(
	tx *gorm.DB,
	candidate canonicalSettlementCandidate,
	workerID string,
) (CanonicalSettlementResult, error) {
	result := CanonicalSettlementResult{
		WithdrawalID: candidate.WithdrawalID, ChainTransactionID: candidate.TransactionID,
		Status: models.WithdrawalStatus(candidate.WithdrawalStatus),
	}

	now, err := dbclock.Wall(tx)
	if err != nil {
		return result, err
	}
	if err := outbound.LinkWithdrawalProjectRole(tx, "canonical EVM", candidate.WithdrawalID,
		candidate.TransactionID, candidate.BlockchainID, now); err != nil {
		return result, err
	}
	if candidate.WithdrawalStatus == string(models.WithdrawalStatusBroadcast) {
		if err := linkCanonicalWithdrawal(tx, candidate, now); err != nil {
			return result, err
		}
		result.Linked = true
		result.Status = models.WithdrawalStatusConfirming
	}

	switch models.ChainTransactionState(candidate.TransactionState) {
	case models.ChainTransactionStateDetected, models.ChainTransactionStateConfirming:
		if !result.Linked {
			return result, ErrCanonicalSettlementConflict
		}
		// withdrawals_lifecycle_outbox writes the lifecycle event in this
		// same transaction.
		return result, nil
	case models.ChainTransactionStateConfirmed:
		// Continue below.
	case models.ChainTransactionStateReverted:
		return result, ErrCanonicalSettlementConflict
	default:
		return result, ErrCanonicalSettlementConflict
	}

	if err := validateConfirmedSettlementCandidate(candidate); err != nil {
		return result, err
	}
	if candidate.Kind != string(models.WithdrawalKindPayout) {
		return settleInternalMove(tx, candidate, result, workerID, now)
	}
	reservations, err := lockCanonicalReservations(tx, candidate)
	if err != nil {
		return result, err
	}
	if err := finishCanonicalWithdrawal(tx, candidate, now); err != nil {
		return result, err
	}
	if candidate.TransactionOutcome {
		if err := outbound.RaiseTransferShortfall(tx, candidate.WithdrawalID, candidate.TransactionID); err != nil {
			return result, err
		}
		if err := consumeCanonicalReservation(
			tx, candidate, reservations.principal, models.ProjectAssetPostingRolePrincipal,
			candidate.WithdrawalAmount, workerID, now,
		); err != nil {
			return result, err
		}
	} else if err := releaseCanonicalPrincipal(tx, reservations.principal, workerID, now); err != nil {
		return result, err
	}
	if err := outbound.RaiseFeeHoldOverrun(
		tx, candidate.TransactionID, reservations.fee.ChainAssetID,
		reservations.fee.Amount, candidate.TransactionFee,
	); err != nil {
		return result, err
	}
	if err := consumeCanonicalReservation(
		tx, candidate, reservations.fee, models.ProjectAssetPostingRoleNetworkFee,
		candidate.TransactionFee, workerID, now,
	); err != nil {
		return result, err
	}
	if err := confirmCanonicalNonceAllocation(tx, candidate, now); err != nil {
		return result, err
	}

	result.Status = models.WithdrawalStatusConfirmed
	if !candidate.TransactionOutcome {
		result.Status = models.WithdrawalStatusFailed
	}
	result.Settled = true
	return result, nil
}

// A sweep or gas top-up posts nothing: its legs and fee post from chain effects once its sweep role names the
// transaction. Linked and named already, it waits while the fee is unposted; then every hold is released.
func settleInternalMove(
	tx *gorm.DB, candidate canonicalSettlementCandidate, result CanonicalSettlementResult, workerID string, now time.Time,
) (CanonicalSettlementResult, error) {
	released, err := outbound.ReleaseInternalMoveHolds(
		tx, candidate.WithdrawalID, candidate.TransactionID, candidate.TransactionFee, workerID, now)
	if err != nil || !released {
		return result, err
	}
	if err := finishCanonicalWithdrawal(tx, candidate, now); err != nil {
		return result, err
	}
	if err := confirmCanonicalNonceAllocation(tx, candidate, now); err != nil {
		return result, err
	}
	result.Status, result.Settled = models.WithdrawalStatusConfirmed, true
	if !candidate.TransactionOutcome {
		result.Status = models.WithdrawalStatusFailed
	}
	return result, nil
}

type canonicalSettlementCandidate struct {
	WithdrawalID           uuid.UUID  `gorm:"column:withdrawal_id"`
	Kind                   string     `gorm:"column:kind"`
	BlockchainID           uuid.UUID  `gorm:"column:blockchain_id"`
	ChainAssetID           uuid.UUID  `gorm:"column:chain_asset_id"`
	WithdrawalStatus       string     `gorm:"column:withdrawal_status"`
	WithdrawalAmount       string     `gorm:"column:withdrawal_amount"`
	WithdrawalTxHash       string     `gorm:"column:withdrawal_tx_hash"`
	LinkedTransactionID    *uuid.UUID `gorm:"column:linked_transaction_id"`
	TransactionID          uuid.UUID  `gorm:"column:transaction_id"`
	TransactionState       string     `gorm:"column:transaction_state"`
	TransactionSucceeded   bool       `gorm:"column:transaction_succeeded"`
	TransactionHasOutcome  bool       `gorm:"column:transaction_has_outcome"`
	TransactionFee         string     `gorm:"column:transaction_fee"`
	TransactionRawFee      *string    `gorm:"column:transaction_raw_fee"`
	TransactionSender      *string    `gorm:"column:transaction_sender"`
	TransactionConfirmedAt *time.Time `gorm:"column:transaction_confirmed_at"`
	// The row's sender: a sweep's deposit address, every other kind the treasury.
	SenderAddress string `gorm:"column:sender_address"`
	// The schema's: an ERC-20 call that moved nothing failed, an operator's ruling decides an unclear one.
	TransactionOutcome bool `gorm:"column:transaction_outcome"`
	Ruled              bool `gorm:"column:ruled"`
}

func lockNextCanonicalWithdrawal(
	tx *gorm.DB,
	networkIDs []uuid.UUID,
) (canonicalSettlementCandidate, error) {
	var candidate canonicalSettlementCandidate
	result := tx.Raw(`
		SELECT withdrawal.id AS withdrawal_id,
		       withdrawal.kind,
		       withdrawal.blockchain_id,
		       withdrawal.chain_asset_id,
		       withdrawal.status AS withdrawal_status,
		       withdrawal.amount::text AS withdrawal_amount,
		       withdrawal.tx_hash AS withdrawal_tx_hash,
		       withdrawal.chain_transaction_id AS linked_transaction_id,
		       transaction.id AS transaction_id,
		       transaction.state AS transaction_state,
		       COALESCE(transaction.succeeded, FALSE) AS transaction_succeeded,
		       transaction.succeeded IS NOT NULL AS transaction_has_outcome,
		       COALESCE(public.withdrawal_transaction_outcome(withdrawal.id, transaction.id), FALSE)
		           AS transaction_outcome,
		       EXISTS (SELECT 1 FROM withdrawal_settlement_rulings AS ruling
		                WHERE ruling.withdrawal_id = withdrawal.id
		                  AND ruling.chain_transaction_id = transaction.id) AS ruled,
		       COALESCE(transaction.fee::text, '') AS transaction_fee,
		       transaction.raw_fee AS transaction_raw_fee,
		       transaction.sender_address AS transaction_sender,
		       transaction.confirmed_at AS transaction_confirmed_at,
		       `+laneAddress("withdrawal")+` AS sender_address
		  FROM withdrawals AS withdrawal
		  JOIN chain_transactions AS transaction
		    ON transaction.blockchain_id = withdrawal.blockchain_id
		   AND transaction.tx_hash = withdrawal.tx_hash
		  JOIN blockchains AS blockchain
		    ON blockchain.id = withdrawal.blockchain_id
		  JOIN chains AS chain
		    ON chain.id = blockchain.chain_id
		  JOIN chain_signer_bindings AS signer
		    ON signer.blockchain_id = withdrawal.blockchain_id
		 WHERE (
		       withdrawal.status = 'broadcast' OR
		       (withdrawal.status = 'confirming' AND transaction.state IN ('confirmed', 'reverted'))
		 )
		   AND withdrawal.tx_hash IS NOT NULL
		   AND (withdrawal.chain_transaction_id IS NULL OR withdrawal.chain_transaction_id = transaction.id)
		   AND NOT EXISTS (
		       SELECT 1
		         FROM outbound_canonical_reorg_cases reorg_case
		        WHERE reorg_case.withdrawal_id = withdrawal.id
		          AND reorg_case.status <> 'resolved'
		   )
		   AND (chain.code IN ('ethereum', 'bsc') OR chain.code ~ '^evm-[1-9][0-9]*$')
		   AND withdrawal.blockchain_id IN ?
		   AND `+outbound.NotQuarantined+`
		   -- An internal move already linked waits apart for its fee's posting, so it heads no queue meanwhile.
		   AND NOT (withdrawal.kind <> 'payout' AND withdrawal.chain_transaction_id IS NOT DISTINCT FROM transaction.id
		            AND COALESCE(transaction.fee, 0) > 0 AND NOT `+outbound.FeePosted+`)
		 ORDER BY `+outbound.RefusedLast+`,
		          CASE transaction.state WHEN 'confirmed' THEN 0 WHEN 'reverted' THEN 1 ELSE 2 END,
		          withdrawal.created_at, withdrawal.id
		 LIMIT 1
		 FOR UPDATE OF withdrawal, transaction SKIP LOCKED
	`, networkIDs).Scan(&candidate)
	if result.Error != nil {
		return canonicalSettlementCandidate{}, fmt.Errorf("lock canonical EVM withdrawal settlement: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return canonicalSettlementCandidate{}, ErrNoCanonicalWithdrawal
	}
	if candidate.WithdrawalID == uuid.Nil || candidate.TransactionID == uuid.Nil ||
		candidate.BlockchainID == uuid.Nil || candidate.ChainAssetID == uuid.Nil {
		return canonicalSettlementCandidate{}, ErrCanonicalSettlementConflict
	}
	return candidate, nil
}

func linkCanonicalWithdrawal(tx *gorm.DB, candidate canonicalSettlementCandidate, now time.Time) error {
	result := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'confirming', chain_transaction_id = ?, updated_at = ?
		 WHERE id = ?
		   AND blockchain_id = ?
		   AND status = 'broadcast'
		   AND tx_hash = ?
		   AND chain_transaction_id IS NULL
	`, candidate.TransactionID, now, candidate.WithdrawalID,
		candidate.BlockchainID, candidate.WithdrawalTxHash)
	if result.Error != nil {
		return fmt.Errorf("link canonical EVM withdrawal transaction: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrCanonicalSettlementConflict
	}
	return nil
}

func validateConfirmedSettlementCandidate(candidate canonicalSettlementCandidate) error {
	if !candidate.TransactionHasOutcome || candidate.TransactionConfirmedAt == nil ||
		candidate.TransactionSender == nil ||
		!strings.EqualFold(*candidate.TransactionSender, candidate.SenderAddress) ||
		candidate.WithdrawalTxHash == "" || candidate.TransactionFee == "" ||
		candidate.TransactionRawFee == nil {
		return ErrCanonicalSettlementConflict
	}
	fee, err := ledger.ParseExactAmount(candidate.TransactionFee)
	if err != nil || fee.IsZero() {
		return ErrCanonicalSettlementConflict
	}
	principal, err := ledger.ParseExactAmount(candidate.WithdrawalAmount)
	if err != nil || principal.IsZero() {
		return ErrCanonicalSettlementConflict
	}
	return nil
}

type canonicalReservations struct {
	principal canonicalReservation
	fee       canonicalReservation
}

type canonicalReservation struct {
	ID                    uuid.UUID `gorm:"column:id"`
	ProjectAssetAccountID uuid.UUID `gorm:"column:project_asset_account_id"`
	ChainAssetID          uuid.UUID `gorm:"column:chain_asset_id"`
	Purpose               string    `gorm:"column:purpose"`
	Amount                string    `gorm:"column:amount"`
}

func lockCanonicalReservations(tx *gorm.DB, candidate canonicalSettlementCandidate) (canonicalReservations, error) {
	var rows []canonicalReservation
	result := tx.Raw(`
		SELECT id, project_asset_account_id, chain_asset_id, purpose, amount::text AS amount
		  FROM withdrawal_reservations
		 WHERE withdrawal_id = ?
		   AND blockchain_id = ?
		   AND status = 'active'
		 ORDER BY purpose
		 FOR UPDATE
	`, candidate.WithdrawalID, candidate.BlockchainID).Scan(&rows)
	if result.Error != nil {
		return canonicalReservations{}, fmt.Errorf("lock canonical EVM withdrawal reservations: %w", result.Error)
	}
	if len(rows) != 2 {
		return canonicalReservations{}, ErrCanonicalSettlementConflict
	}
	var reservations canonicalReservations
	for _, row := range rows {
		switch row.Purpose {
		case string(models.WithdrawalReservationPurposePrincipal):
			reservations.principal = row
		case string(models.WithdrawalReservationPurposeNetworkFee):
			reservations.fee = row
		default:
			return canonicalReservations{}, ErrCanonicalSettlementConflict
		}
	}
	if reservations.principal.ID == uuid.Nil || reservations.fee.ID == uuid.Nil ||
		reservations.principal.ChainAssetID != candidate.ChainAssetID ||
		reservations.principal.Amount != candidate.WithdrawalAmount {
		return canonicalReservations{}, ErrCanonicalSettlementConflict
	}
	// A fee past its hold still settles, beside the incident RaiseFeeHoldOverrun writes.
	if _, err := ledger.ParseExactAmount(reservations.fee.Amount); err != nil {
		return canonicalReservations{}, ErrCanonicalSettlementConflict
	}
	return reservations, nil
}

func finishCanonicalWithdrawal(tx *gorm.DB, candidate canonicalSettlementCandidate, now time.Time) error {
	updates := map[string]any{
		"completed_at": now, "updated_at": now,
	}
	status := models.WithdrawalStatusConfirmed
	if !candidate.TransactionOutcome {
		status = models.WithdrawalStatusFailed
		updates["failure_code"] = "protocol_execution_failed"
		updates["failure_message"] = "transaction execution reverted"
		if candidate.TransactionSucceeded {
			updates["failure_message"] = outbound.UndeliveredMessage(candidate.Ruled)
		}
		updates["failure_retryable"] = false
	}
	updates["status"] = status
	result := tx.Table("withdrawals").Where(
		"id = ? AND blockchain_id = ? AND chain_transaction_id = ? AND status = 'confirming'",
		candidate.WithdrawalID, candidate.BlockchainID, candidate.TransactionID,
	).Updates(updates)
	if result.Error != nil {
		return fmt.Errorf("finish canonical EVM withdrawal: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrCanonicalSettlementConflict
	}
	return nil
}

func consumeCanonicalReservation(
	tx *gorm.DB,
	candidate canonicalSettlementCandidate,
	reservation canonicalReservation,
	role models.ProjectAssetPostingRole,
	amountText string,
	workerID string,
	now time.Time,
) error {
	amount, err := ledger.ParseExactAmount(amountText)
	if err != nil || amount.IsZero() {
		return ErrCanonicalSettlementConflict
	}
	postingID := canonicalSettlementUUID(string(role), candidate.WithdrawalID)
	posting := models.ProjectAssetPosting{
		ID: postingID, ProjectAssetAccountID: reservation.ProjectAssetAccountID,
		BlockchainID: candidate.BlockchainID, ChainAssetID: reservation.ChainAssetID,
		Direction: models.ProjectAssetPostingDirectionDebit, Amount: amount, RawAmount: amount.String(),
		Role: role, SourceType: models.ProjectAssetPostingSourceWithdrawalSettlement,
		WithdrawalID: &candidate.WithdrawalID, CreatedBy: workerID,
		EffectiveAt: now, CreatedAt: now,
	}
	if err := tx.Omit(clause.Associations).Create(&posting).Error; err != nil {
		return fmt.Errorf("append canonical EVM withdrawal %s posting: %w", role, err)
	}
	result := tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'consumed', settlement_posting_id = ?, terminal_at = ?, updated_at = ?
		 WHERE id = ?
		   AND withdrawal_id = ?
		   AND blockchain_id = ?
		   AND status = 'active'
	`, postingID, now, now, reservation.ID, candidate.WithdrawalID,
		candidate.BlockchainID)
	if result.Error != nil {
		return fmt.Errorf("consume canonical EVM withdrawal %s reservation: %w", role, result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrCanonicalSettlementConflict
	}
	return nil
}

func releaseCanonicalPrincipal(tx *gorm.DB, reservation canonicalReservation, workerID string, now time.Time) error {
	result := tx.Exec(`
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = 'protocol_execution_failed',
		       released_by = ?, terminal_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'active' AND purpose = 'principal'
	`, workerID, now, now, reservation.ID)
	if result.Error != nil {
		return fmt.Errorf("release failed canonical EVM withdrawal principal: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrCanonicalSettlementConflict
	}
	return nil
}

func confirmCanonicalNonceAllocation(tx *gorm.DB, candidate canonicalSettlementCandidate, now time.Time) error {
	result := tx.Exec(`
		UPDATE evm_nonce_allocations AS allocation
		   SET status = 'confirmed', terminal_at = ?, updated_at = ?
		  FROM signed_transaction_intents AS intent
		 WHERE intent.withdrawal_id = ?
		   AND intent.blockchain_id = ?
		   AND intent.tx_hash = ?
		   AND intent.evm_nonce_allocation_id = allocation.id
		   AND allocation.withdrawal_id = intent.withdrawal_id
		   AND allocation.blockchain_id = intent.blockchain_id
		   AND allocation.status = 'broadcast'
	`, now, now, candidate.WithdrawalID,
		candidate.BlockchainID, candidate.WithdrawalTxHash)
	if result.Error != nil {
		return fmt.Errorf("confirm canonical EVM nonce allocation: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrCanonicalSettlementConflict
	}
	return nil
}

func canonicalSettlementUUID(kind string, withdrawalID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("fiatless:evm:settlement:"+kind+":"+withdrawalID.String()))
}
