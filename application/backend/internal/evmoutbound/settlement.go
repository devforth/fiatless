package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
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

// Never queries a node or trusts an indexer. An empty allowlist is invalid, never "all networks". reorgDepth is the
// deepest reorg the scanner follows: a held payment's failed send settles only below it.
func (s *Store) ProcessNextCanonicalWithdrawalForNetworks(
	ctx context.Context,
	workerID string,
	networkIDs []uuid.UUID,
	reorgDepth uint64,
) (CanonicalSettlementResult, error) {
	allowed, err := normalizeReconciliationNetworkAllowlist(networkIDs)
	if err != nil {
		return CanonicalSettlementResult{}, ErrCanonicalSettlementConflict
	}
	return s.processNextCanonicalWithdrawal(ctx, workerID, allowed, reorgDepth)
}

func (s *Store) processNextCanonicalWithdrawal(
	ctx context.Context,
	workerID string,
	networkIDs []uuid.UUID,
	reorgDepth uint64,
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
		candidate, err := lockNextCanonicalWithdrawal(tx, networkIDs, reorgDepth)
		if err != nil {
			return err
		}
		refused, err = outbound.SettleOrRecordRefusal(tx, candidate.WithdrawalID, func(tx *gorm.DB) error {
			settled, err := settleCanonicalWithdrawal(tx, candidate, workerID)
			result = settled
			if errors.Is(err, outbound.ErrStateConflict) {
				return fmt.Errorf("%w: %w", ErrCanonicalSettlementConflict, err)
			}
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
	if err := outbound.LinkWithdrawalLedgerRole(tx, "canonical EVM", candidate.WithdrawalID,
		candidate.TransactionID, candidate.BlockchainID, now); err != nil {
		return result, err
	}
	if candidate.WithdrawalStatus == string(models.WithdrawalStatusBroadcast) {
		if err := outbound.LinkConfirming(tx, candidate.WithdrawalID, candidate.TransactionID,
			candidate.WithdrawalTxHash, true, now); err != nil {
			return result, fmt.Errorf("link canonical EVM withdrawal transaction: %w", err)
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
	default:
		return result, ErrCanonicalSettlementConflict
	}

	if err := validateConfirmedSettlementCandidate(candidate); err != nil {
		return result, err
	}
	if candidate.Kind != string(models.WithdrawalKindPayout) {
		// It posts nothing: its legs and fee post from chain effects once its sweep role, linked above, names the
		// transaction. It waits while the fee is unposted.
		released, err := outbound.ReleaseInternalMoveHolds(
			tx, candidate.WithdrawalID, candidate.TransactionID, candidate.TransactionFee, workerID, now)
		if err != nil || !released {
			return result, err
		}
	} else if err := settlePayoutHolds(tx, candidate, workerID, now); err != nil {
		return result, err
	}
	failureMessage := "transaction execution reverted"
	if candidate.TransactionSucceeded {
		failureMessage = outbound.UndeliveredMessage(candidate.Ruled)
	}
	if err := outbound.FinishWithdrawal(tx, candidate.WithdrawalID, candidate.TransactionID,
		candidate.TransactionOutcome, failureMessage, now); err != nil {
		return result, fmt.Errorf("finish canonical EVM withdrawal: %w", err)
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

func settlePayoutHolds(
	tx *gorm.DB, candidate canonicalSettlementCandidate, workerID string, now time.Time,
) error {
	holds, err := lockCanonicalReservations(tx, candidate)
	if err != nil {
		return err
	}
	return outbound.SettleHolds(tx, holds, outbound.Settlement{
		Lane: "EVM", WithdrawalID: candidate.WithdrawalID, BlockchainID: candidate.BlockchainID,
		TransactionID: candidate.TransactionID, Delivered: candidate.TransactionOutcome, Fee: candidate.TransactionFee,
		PostingID: func(role models.LedgerPostingRole) uuid.UUID {
			return canonicalSettlementUUID(string(role), candidate.WithdrawalID)
		},
		Owner: workerID, At: now,
	})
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
	reorgDepth uint64,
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
		       (withdrawal.status = 'broadcast' AND transaction.state <> 'reverted') OR
		       (withdrawal.status = 'confirming' AND transaction.state = 'confirmed')
		 )
		   AND withdrawal.tx_hash IS NOT NULL
		   AND (withdrawal.chain_transaction_id IS NULL OR withdrawal.chain_transaction_id = transaction.id)
		   AND (chain.code IN ('ethereum', 'bsc') OR chain.code ~ '^evm-[1-9][0-9]*$')
		   AND withdrawal.blockchain_id IN ?
		   AND `+outbound.NotQuarantined+`
		   -- An internal move already linked waits apart for its fee's posting, so it heads no queue meanwhile.
		   AND NOT (withdrawal.kind <> 'payout' AND withdrawal.chain_transaction_id IS NOT DISTINCT FROM transaction.id
		            AND COALESCE(transaction.fee, 0) > 0 AND NOT `+outbound.FeePosted+`)
		   -- A held payment's send that failed stays live while a reorg the scanner follows can take its failure: it
		   -- may pay on the other branch, and the shop is asked again only once it cannot.
		   AND NOT (withdrawal.payment_hold_id IS NOT NULL AND transaction.state = 'confirmed'
		            AND public.withdrawal_transaction_outcome(withdrawal.id, transaction.id) IS NOT TRUE
		            AND (transaction.inclusion_position
		                 <= public.evm_nonce_proof_position(withdrawal.blockchain_id, ?::bigint)) IS NOT TRUE)
		 ORDER BY `+outbound.RefusedLast+`,
		          CASE transaction.state WHEN 'confirmed' THEN 0 ELSE 1 END,
		          withdrawal.created_at, withdrawal.id
		 LIMIT 1
		 FOR UPDATE OF withdrawal, transaction SKIP LOCKED
	`, networkIDs, int64(reorgDepth)).Scan(&candidate) //nolint:gosec // G115: NewWorkerWithConfig held it to MaxInt64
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

// A payout's two holds, exactly: the principal's is of the payout's asset and amount. It goes first, so its posting
// locks its ledger account before the fee's.
func lockCanonicalReservations(tx *gorm.DB, candidate canonicalSettlementCandidate) ([]outbound.ActiveHold, error) {
	holds, err := outbound.LockActiveHolds(tx, candidate.WithdrawalID)
	if err != nil {
		return nil, fmt.Errorf("lock canonical EVM withdrawal reservations: %w", err)
	}
	// Locked in the order of their purposes: network_fee, principal.
	if len(holds) != 2 || holds[0].Purpose != string(models.WithdrawalReservationPurposeNetworkFee) ||
		holds[1].Purpose != string(models.WithdrawalReservationPurposePrincipal) ||
		holds[1].ChainAssetID != candidate.ChainAssetID || holds[1].Amount != candidate.WithdrawalAmount {
		return nil, ErrCanonicalSettlementConflict
	}
	return []outbound.ActiveHold{holds[1], holds[0]}, nil
}

func confirmCanonicalNonceAllocation(tx *gorm.DB, candidate canonicalSettlementCandidate, now time.Time) error {
	result := tx.Exec(`
		UPDATE evm_nonce_allocations AS allocation
		   SET status = 'confirmed', updated_at = ?
		  FROM signed_transaction_intents AS intent
		 WHERE intent.withdrawal_id = ?
		   AND intent.blockchain_id = ?
		   AND intent.tx_hash = ?
		   AND intent.evm_nonce_allocation_id = allocation.id
		   AND allocation.withdrawal_id = intent.withdrawal_id
		   AND allocation.blockchain_id = intent.blockchain_id
		   AND allocation.status = 'broadcast'
	`, now, candidate.WithdrawalID,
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
