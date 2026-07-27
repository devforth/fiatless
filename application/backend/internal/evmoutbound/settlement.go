package evmoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrNoCanonicalWithdrawal       = errors.New("no EVM withdrawal requires canonical settlement")
	ErrCanonicalSettlementConflict = errors.New("EVM withdrawal canonical settlement evidence conflicts")
)

// CanonicalSettlementResult reports only safe durable identities. A detected
// transaction may be linked before it is final; Settled is true only after the
// exact principal/fee holds reach terminal accounting states.
type CanonicalSettlementResult struct {
	WithdrawalID       uuid.UUID
	ChainTransactionID uuid.UUID
	Status             models.WithdrawalStatus
	Linked             bool
	Settled            bool
}

// ProcessNextCanonicalWithdrawal links one broadcast EVM withdrawal to the
// canonical node transaction with the same hash, then settles it once the
// shared confirmation worker has proved the transaction confirmed. It never
// queries a node and never trusts an indexer observation.
func (s *Store) ProcessNextCanonicalWithdrawal(
	ctx context.Context,
	workerID string,
) (CanonicalSettlementResult, error) {
	return s.processNextCanonicalWithdrawal(ctx, workerID, nil)
}

// ProcessNextCanonicalWithdrawalForNetworks limits settlement to the exact
// runtime networks owned by the caller. An empty allowlist never means all
// networks; the unscoped compatibility method above is explicit about that.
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
	allNetworks := len(networkIDs) == 0
	if allNetworks {
		networkIDs = []uuid.UUID{uuid.Nil}
	}

	var result CanonicalSettlementResult
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, err := lockNextCanonicalWithdrawal(tx, allNetworks, networkIDs)
		if err != nil {
			return err
		}
		result = CanonicalSettlementResult{
			WithdrawalID: candidate.WithdrawalID, ChainTransactionID: candidate.TransactionID,
			Status: models.WithdrawalStatus(candidate.WithdrawalStatus),
		}

		now, err := settlementDatabaseTime(tx)
		if err != nil {
			return err
		}
		if err := ensureWithdrawalTransactionRole(tx, candidate, now); err != nil {
			return err
		}
		if candidate.WithdrawalStatus == string(models.WithdrawalStatusBroadcast) {
			if err := linkCanonicalWithdrawal(tx, candidate, now); err != nil {
				return err
			}
			result.Linked = true
			result.Status = models.WithdrawalStatusConfirming
		}

		switch models.ChainTransactionState(candidate.TransactionState) {
		case models.ChainTransactionStateDetected, models.ChainTransactionStateConfirming:
			if !result.Linked {
				return ErrCanonicalSettlementConflict
			}
			return appendWithdrawalSettlementEvent(tx, candidate, models.WithdrawalStatusConfirming, now)
		case models.ChainTransactionStateConfirmed:
			// Continue below.
		case models.ChainTransactionStateReverted:
			return ErrCanonicalSettlementConflict
		default:
			return ErrCanonicalSettlementConflict
		}

		if err := validateConfirmedSettlementCandidate(candidate); err != nil {
			return err
		}
		reservations, err := lockCanonicalReservations(tx, candidate)
		if err != nil {
			return err
		}
		if err := finishCanonicalWithdrawal(tx, candidate, now); err != nil {
			return err
		}
		if candidate.TransactionSucceeded {
			if err := consumeCanonicalReservation(
				tx, candidate, reservations.principal, models.ProjectAssetPostingRolePrincipal,
				candidate.WithdrawalAmount, workerID, now,
			); err != nil {
				return err
			}
		} else if err := releaseCanonicalPrincipal(tx, reservations.principal, workerID, now); err != nil {
			return err
		}
		if err := consumeCanonicalReservation(
			tx, candidate, reservations.fee, models.ProjectAssetPostingRoleNetworkFee,
			candidate.TransactionFee, workerID, now,
		); err != nil {
			return err
		}
		if err := confirmCanonicalNonceAllocation(tx, candidate, now); err != nil {
			return err
		}

		status := models.WithdrawalStatusConfirmed
		if !candidate.TransactionSucceeded {
			status = models.WithdrawalStatusFailed
		}
		if err := appendWithdrawalSettlementEvent(tx, candidate, status, now); err != nil {
			return err
		}
		result.Status = status
		result.Settled = true
		return nil
	})
	if err != nil {
		return CanonicalSettlementResult{}, err
	}
	return result, nil
}

type canonicalSettlementCandidate struct {
	WithdrawalID           uuid.UUID  `gorm:"column:withdrawal_id"`
	ProjectID              uuid.UUID  `gorm:"column:project_id"`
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
	SignerAddress          string     `gorm:"column:signer_address"`
}

func lockNextCanonicalWithdrawal(
	tx *gorm.DB,
	allNetworks bool,
	networkIDs []uuid.UUID,
) (canonicalSettlementCandidate, error) {
	var candidate canonicalSettlementCandidate
	result := tx.Raw(`
		SELECT withdrawal.id AS withdrawal_id,
		       withdrawal.project_id,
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
		       COALESCE(transaction.fee::text, '') AS transaction_fee,
		       transaction.raw_fee AS transaction_raw_fee,
		       transaction.sender_address AS transaction_sender,
		       transaction.confirmed_at AS transaction_confirmed_at,
		       signer.main_address AS signer_address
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
		   AND signer.activated_at <= clock_timestamp()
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
		   AND (? OR withdrawal.blockchain_id IN ?)
		 ORDER BY CASE transaction.state WHEN 'confirmed' THEN 0 WHEN 'reverted' THEN 1 ELSE 2 END,
		          withdrawal.created_at, withdrawal.id
		 LIMIT 1
		 FOR UPDATE OF withdrawal, transaction SKIP LOCKED
	`, allNetworks, networkIDs).Scan(&candidate)
	if result.Error != nil {
		return canonicalSettlementCandidate{}, fmt.Errorf("lock canonical EVM withdrawal settlement: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return canonicalSettlementCandidate{}, ErrNoCanonicalWithdrawal
	}
	if candidate.WithdrawalID == uuid.Nil || candidate.TransactionID == uuid.Nil ||
		candidate.ProjectID == uuid.Nil || candidate.BlockchainID == uuid.Nil || candidate.ChainAssetID == uuid.Nil {
		return canonicalSettlementCandidate{}, ErrCanonicalSettlementConflict
	}
	return candidate, nil
}

func ensureWithdrawalTransactionRole(tx *gorm.DB, candidate canonicalSettlementCandidate, now time.Time) error {
	role := models.ProjectChainTransactionRole{
		ProjectID: candidate.ProjectID, ChainTransactionID: candidate.TransactionID,
		BlockchainID: candidate.BlockchainID, Role: models.ProjectTransactionSourceWithdrawal,
		CreatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Omit(clause.Associations).Create(&role).Error; err != nil {
		return fmt.Errorf("link canonical EVM withdrawal project role: %w", err)
	}
	var count int64
	if err := tx.Model(&models.ProjectChainTransactionRole{}).Where(
		"project_id = ? AND chain_transaction_id = ? AND blockchain_id = ? AND role = 'withdrawal'",
		candidate.ProjectID, candidate.TransactionID, candidate.BlockchainID,
	).Count(&count).Error; err != nil {
		return fmt.Errorf("verify canonical EVM withdrawal project role: %w", err)
	}
	if count != 1 {
		return ErrCanonicalSettlementConflict
	}
	return nil
}

func linkCanonicalWithdrawal(tx *gorm.DB, candidate canonicalSettlementCandidate, now time.Time) error {
	result := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'confirming', chain_transaction_id = ?, updated_at = ?
		 WHERE id = ?
		   AND project_id = ?
		   AND blockchain_id = ?
		   AND status = 'broadcast'
		   AND tx_hash = ?
		   AND chain_transaction_id IS NULL
	`, candidate.TransactionID, now, candidate.WithdrawalID, candidate.ProjectID,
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
		!strings.EqualFold(*candidate.TransactionSender, candidate.SignerAddress) ||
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
		   AND project_id = ?
		   AND blockchain_id = ?
		   AND status = 'active'
		 ORDER BY purpose
		 FOR UPDATE
	`, candidate.WithdrawalID, candidate.ProjectID, candidate.BlockchainID).Scan(&rows)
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
	feeHold, err := ledger.ParseExactAmount(reservations.fee.Amount)
	if err != nil {
		return canonicalReservations{}, ErrCanonicalSettlementConflict
	}
	actualFee, err := ledger.ParseExactAmount(candidate.TransactionFee)
	if err != nil || feeHold.Cmp(actualFee) < 0 {
		return canonicalReservations{}, ErrCanonicalSettlementConflict
	}
	return reservations, nil
}

func finishCanonicalWithdrawal(tx *gorm.DB, candidate canonicalSettlementCandidate, now time.Time) error {
	updates := map[string]any{
		"completed_at": now, "updated_at": now,
	}
	status := models.WithdrawalStatusConfirmed
	if !candidate.TransactionSucceeded {
		status = models.WithdrawalStatusFailed
		updates["failure_code"] = "protocol_execution_failed"
		updates["failure_message"] = "transaction execution reverted"
		updates["failure_retryable"] = false
	}
	updates["status"] = status
	result := tx.Table("withdrawals").Where(
		"id = ? AND project_id = ? AND blockchain_id = ? AND chain_transaction_id = ? AND status = 'confirming'",
		candidate.WithdrawalID, candidate.ProjectID, candidate.BlockchainID, candidate.TransactionID,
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
		ProjectID: candidate.ProjectID, BlockchainID: candidate.BlockchainID,
		ChainAssetID: reservation.ChainAssetID,
		Direction:    models.ProjectAssetPostingDirectionDebit, Amount: amount, RawAmount: amount.String(),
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
		   AND project_id = ?
		   AND blockchain_id = ?
		   AND status = 'active'
	`, postingID, now, now, reservation.ID, candidate.WithdrawalID,
		candidate.ProjectID, candidate.BlockchainID)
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
		   AND intent.project_id = ?
		   AND intent.blockchain_id = ?
		   AND intent.tx_hash = ?
		   AND intent.evm_nonce_allocation_id = allocation.id
		   AND allocation.withdrawal_id = intent.withdrawal_id
		   AND allocation.blockchain_id = intent.blockchain_id
		   AND allocation.status = 'broadcast'
	`, now, now, candidate.WithdrawalID, candidate.ProjectID,
		candidate.BlockchainID, candidate.WithdrawalTxHash)
	if result.Error != nil {
		return fmt.Errorf("confirm canonical EVM nonce allocation: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrCanonicalSettlementConflict
	}
	return nil
}

type withdrawalSettlementPayload struct {
	WithdrawalID  string `json:"withdrawal_id"`
	NetworkID     string `json:"network_id"`
	AssetID       string `json:"asset_id"`
	TransactionID string `json:"transaction_id"`
	TxHash        string `json:"tx_hash"`
	Status        string `json:"status"`
}

func appendWithdrawalSettlementEvent(
	tx *gorm.DB,
	candidate canonicalSettlementCandidate,
	status models.WithdrawalStatus,
	now time.Time,
) error {
	payload, err := json.Marshal(withdrawalSettlementPayload{
		WithdrawalID: candidate.WithdrawalID.String(), NetworkID: candidate.BlockchainID.String(),
		AssetID: candidate.ChainAssetID.String(), TransactionID: candidate.TransactionID.String(),
		TxHash: candidate.WithdrawalTxHash, Status: string(status),
	})
	if err != nil {
		return errors.New("encode safe canonical EVM withdrawal settlement event")
	}
	eventType := "withdrawal." + string(status)
	record := models.OutboxEvent{
		ID:               canonicalSettlementUUID("event:"+string(status), candidate.WithdrawalID),
		ProjectID:        &candidate.ProjectID,
		DeduplicationKey: "withdrawal:" + candidate.WithdrawalID.String() + ":" + eventType,
		EventType:        eventType, AggregateType: "withdrawal", AggregateID: candidate.WithdrawalID.String(),
		SchemaVersion: 1, Payload: datatypes.JSON(payload), OccurredAt: now,
		AvailableAt: now, CreatedAt: now,
	}
	if err := tx.Omit(clause.Associations).Create(&record).Error; err != nil {
		return fmt.Errorf("append canonical EVM withdrawal settlement event: %w", err)
	}
	return nil
}

func settlementDatabaseTime(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{}, fmt.Errorf("read canonical EVM settlement database time: %w", err)
	}
	if now.IsZero() {
		return time.Time{}, errors.New("canonical EVM settlement database time is unavailable")
	}
	return now.UTC(), nil
}

func canonicalSettlementUUID(kind string, withdrawalID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("fiatless:evm:settlement:"+kind+":"+withdrawalID.String()))
}
