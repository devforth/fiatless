package evmoutbound

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	ErrInvalidPreparedRecovery         = errors.New("invalid EVM prepared-attempt recovery")
	ErrInvalidPreparedRecoveryEvidence = errors.New("invalid durable EVM prepared-attempt evidence")
	ErrPreparedRecoveryFailed          = errors.New("recover expired EVM prepared attempt failed")
)

// The most contradictory payouts one cycle passes over; a test lowers it.
var preparedRecoveryPasses = 32

const (
	recoveryMaxSignedTransactionBytes = 1 << 20
	recoveryExpiredSafeCode           = "prepared_attempt_lease_expired"
	recoveryInvalidSafeCode           = "prepared_evidence_invalid"
	recoveryExpiredAttemptContext     = `{"exact_persisted_bytes":true,"phase":"crash_after_prepare_recovered"}`
	recoveryInvalidAttemptContext     = `{"exact_persisted_bytes":false,"phase":"invalid_prepared_evidence"}`
	recoveryExpiredCaseContext        = `{"exact_signed_intent":true,"recovery":"expired_prepared_attempt"}`
	recoveryInvalidCaseContext        = `{"exact_signed_intent":false,"recovery":"expired_prepared_attempt"}`
)

func (s *Store) RecoverExpiredPreparedAttemptForNetworks(
	ctx context.Context,
	recoveredBy string,
	networkIDs []uuid.UUID,
) error {
	allowed, err := normalizeReconciliationNetworkAllowlist(networkIDs)
	if err != nil {
		return ErrInvalidPreparedRecovery
	}
	// A payout whose rows contradict each other is named and passed over, so the payouts behind it recover. A cycle
	// that passed over as many as it may leaves where it stopped, and the next resumes after it, so no number of them
	// stops the payouts behind; once none is left after it, the ones before come round again.
	var invalid []error
	var passed []uuid.UUID
	after := s.preparedRecoveryAfter.Load()
	for {
		position, err := s.recoverExpiredPreparedAttempt(ctx, recoveredBy, allowed, passed, after)
		switch {
		case errors.Is(err, ErrInvalidPreparedRecoveryEvidence) && position != nil:
			invalid = append(invalid, fmt.Errorf("%w: withdrawal %s", err, position.withdrawalID))
			if passed = append(passed, position.withdrawalID); len(passed) >= preparedRecoveryPasses {
				s.preparedRecoveryAfter.Store(position)
				return errors.Join(invalid...)
			}
		case err == nil && position == nil && after != nil:
			after = nil
			s.preparedRecoveryAfter.Store(nil)
		default:
			return errors.Join(append(invalid, err)...)
		}
	}
}

// Where a candidate sits in the recovery's order.
type preparedRecoveryPosition struct {
	withdrawalID     uuid.UUID
	leaseExpiresAt   time.Time
	attemptCreatedAt time.Time
	attemptID        uuid.UUID
}

// The candidate comes back once found, past after; err is ErrInvalidPreparedRecoveryEvidence when its evidence
// contradicts itself.
func (s *Store) recoverExpiredPreparedAttempt(
	ctx context.Context,
	recoveredBy string,
	networkIDs []uuid.UUID,
	passed []uuid.UUID,
	after *preparedRecoveryPosition,
) (*preparedRecoveryPosition, error) {
	recoveredBy = strings.TrimSpace(recoveredBy)
	if s == nil || s.db == nil || ctx == nil || recoveredBy == "" || len(recoveredBy) > 255 {
		return nil, ErrInvalidPreparedRecovery
	}
	var position *preparedRecoveryPosition
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		candidate, found, err := recoveryLockCandidate(tx, networkIDs, passed, after)
		if err != nil || !found {
			return err
		}
		position = &preparedRecoveryPosition{
			withdrawalID: candidate.WithdrawalID, leaseExpiresAt: candidate.WithdrawalLeaseExpiry,
			attemptCreatedAt: candidate.AttemptCreatedAt, attemptID: candidate.AttemptID,
		}
		allocation, err := recoveryLockAllocation(tx, candidate)
		if err != nil {
			return err
		}
		reservations, err := recoveryLockReservations(tx, candidate.WithdrawalID)
		if err != nil {
			return err
		}
		if !recoveryStructuralEvidenceValid(candidate, allocation, reservations) {
			// Contradictory rows cannot identify the allocation and holds operator attention would fence.
			return ErrInvalidPreparedRecoveryEvidence
		}

		evidenceValid := recoveryCryptographicEvidenceValid(candidate, allocation)
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		if err := recoveryMarkAttemptAmbiguous(tx, candidate, evidenceValid, now); err != nil {
			return err
		}
		if err := recoveryMarkAllocationRequired(tx, candidate, allocation, now); err != nil {
			return err
		}
		caseID, err := recoveryInsertCase(tx, candidate, recoveredBy, evidenceValid, now)
		if err != nil {
			return err
		}
		if !evidenceValid {
			return recoveryRequestOperatorAttention(tx, caseID, now)
		}
		return nil
	})
	if err == nil || errors.Is(err, ErrInvalidPreparedRecoveryEvidence) || errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return position, err
	}
	return position, ErrPreparedRecoveryFailed
}

type recoveryCandidate struct {
	AttemptID             uuid.UUID  `gorm:"column:attempt_id"`
	AttemptCreatedAt      time.Time  `gorm:"column:attempt_created_at"`
	AttemptToken          uuid.UUID  `gorm:"column:attempt_token"`
	AttemptNumber         int        `gorm:"column:attempt_number"`
	AttemptWorker         string     `gorm:"column:attempt_worker"`
	AttemptFence          int64      `gorm:"column:attempt_fence"`
	AttemptInitialContext bool       `gorm:"column:attempt_initial_context"`
	AttemptStartedAt      time.Time  `gorm:"column:attempt_started_at"`
	IntentID              uuid.UUID  `gorm:"column:intent_id"`
	IntentBlockchainID    uuid.UUID  `gorm:"column:intent_blockchain_id"`
	IntentAssetID         uuid.UUID  `gorm:"column:intent_asset_id"`
	IntentGeneration      int64      `gorm:"column:intent_generation"`
	IntentFence           int64      `gorm:"column:intent_fence"`
	IntentProtocol        string     `gorm:"column:intent_protocol"`
	IntentIdentity        string     `gorm:"column:intent_identity"`
	IntentAllocationID    *uuid.UUID `gorm:"column:intent_allocation_id"`
	IntentTxHash          string     `gorm:"column:intent_tx_hash"`
	IntentBytes           []byte     `gorm:"column:intent_bytes"`
	IntentDigest          []byte     `gorm:"column:intent_digest"`
	IntentSignedBy        string     `gorm:"column:intent_signed_by"`
	IntentSignedAt        time.Time  `gorm:"column:intent_signed_at"`
	WithdrawalID          uuid.UUID  `gorm:"column:withdrawal_id"`
	WithdrawalKind        string     `gorm:"column:withdrawal_kind"`
	WithdrawalBlockchain  uuid.UUID  `gorm:"column:withdrawal_blockchain_id"`
	WithdrawalAssetID     uuid.UUID  `gorm:"column:withdrawal_asset_id"`
	WithdrawalOwner       string     `gorm:"column:withdrawal_owner"`
	WithdrawalFence       int64      `gorm:"column:withdrawal_fence"`
	WithdrawalAttempt     int        `gorm:"column:withdrawal_attempt"`
	WithdrawalLeaseExpiry time.Time  `gorm:"column:withdrawal_lease_expiry"`
}

func recoveryLockCandidate(
	tx *gorm.DB,
	networkIDs []uuid.UUID,
	passed []uuid.UUID,
	after *preparedRecoveryPosition,
) (recoveryCandidate, bool, error) {
	var candidate recoveryCandidate
	skipped := make([]string, 0, len(passed))
	for _, id := range passed {
		skipped = append(skipped, id.String())
	}
	resume := []any{true, time.Time{}, time.Time{}, uuid.Nil}
	if after != nil {
		resume = []any{false, after.leaseExpiresAt, after.attemptCreatedAt, after.attemptID}
	}
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		SELECT attempt.id AS attempt_id,
		       attempt.created_at AS attempt_created_at,
		       attempt.attempt_token,
		       attempt.attempt_number,
		       attempt.worker_id AS attempt_worker,
		       attempt.withdrawal_fencing_token AS attempt_fence,
		       attempt.safe_context = ?::jsonb AS attempt_initial_context,
		       attempt.started_at AS attempt_started_at,
		       intent.id AS intent_id,
		       intent.blockchain_id AS intent_blockchain_id,
		       intent.chain_asset_id AS intent_asset_id,
		       intent.signing_generation AS intent_generation,
		       intent.withdrawal_fencing_token AS intent_fence,
		       intent.protocol AS intent_protocol,
		       intent.protocol_identity::text AS intent_identity,
		       intent.evm_nonce_allocation_id AS intent_allocation_id,
		       intent.tx_hash AS intent_tx_hash,
		       intent.signed_transaction_bytes AS intent_bytes,
		       intent.signed_transaction_sha256 AS intent_digest,
		       intent.signed_by AS intent_signed_by,
		       intent.signed_at AS intent_signed_at,
		       withdrawal.id AS withdrawal_id,
		       withdrawal.kind AS withdrawal_kind,
		       withdrawal.blockchain_id AS withdrawal_blockchain_id,
		       withdrawal.chain_asset_id AS withdrawal_asset_id,
		       withdrawal.lease_owner AS withdrawal_owner,
		       withdrawal.lease_fencing_token AS withdrawal_fence,
		       withdrawal.attempt_count AS withdrawal_attempt,
		       withdrawal.lease_expires_at AS withdrawal_lease_expiry
		  FROM outbound_broadcast_attempts AS attempt
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = attempt.signed_transaction_intent_id
		   AND intent.withdrawal_id = attempt.withdrawal_id
		   AND intent.blockchain_id = attempt.blockchain_id
		  JOIN withdrawals AS withdrawal
		    ON withdrawal.id = intent.withdrawal_id
		   AND withdrawal.blockchain_id = intent.blockchain_id
		   AND withdrawal.chain_asset_id = intent.chain_asset_id
		 CROSS JOIN db_time
		 WHERE attempt.status = 'started'
		   AND attempt.reconciliation_case_id IS NULL
		   AND attempt.reconciliation_fencing_token IS NULL
		   AND attempt.provider_reference IS NULL
		   AND attempt.safe_error_code IS NULL
		   AND attempt.completed_at IS NULL
		   AND withdrawal.status = 'signing'
		   AND withdrawal.lease_expires_at IS NOT NULL
		   AND withdrawal.lease_expires_at <= db_time.now
		   AND intent.protocol = 'evm'
		   AND withdrawal.blockchain_id IN ?
		   AND withdrawal.id <> ALL(?::uuid[])
		   AND (?::boolean OR (withdrawal.lease_expires_at, attempt.created_at, attempt.id) >
		                      (?::timestamptz, ?::timestamptz, ?::uuid))
		 ORDER BY withdrawal.lease_expires_at, attempt.created_at, attempt.id
		 FOR UPDATE OF attempt, intent, withdrawal SKIP LOCKED
		 LIMIT 1
	`, append([]any{broadcastAttemptInitialSafeContext, networkIDs, sqlfrag.TextArray(skipped)}, resume...)...).
		Scan(&candidate)
	if result.Error != nil {
		return recoveryCandidate{}, false, result.Error
	}
	return candidate, result.RowsAffected == 1, nil
}

type recoveryAllocation struct {
	ID              uuid.UUID  `gorm:"column:id"`
	NonceStateID    uuid.UUID  `gorm:"column:nonce_state_id"`
	BlockchainID    uuid.UUID  `gorm:"column:blockchain_id"`
	Address         string     `gorm:"column:address"`
	WithdrawalID    uuid.UUID  `gorm:"column:withdrawal_id"`
	Generation      int64      `gorm:"column:generation"`
	Nonce           string     `gorm:"column:nonce"`
	AllocationFence int64      `gorm:"column:allocation_fence"`
	WithdrawalFence int64      `gorm:"column:withdrawal_fence"`
	AllocatedBy     string     `gorm:"column:allocated_by"`
	Status          string     `gorm:"column:status"`
	SignedAt        *time.Time `gorm:"column:signed_at"`
	BroadcastAt     *time.Time `gorm:"column:broadcast_at"`
}

func recoveryLockAllocation(tx *gorm.DB, candidate recoveryCandidate) (recoveryAllocation, error) {
	if candidate.IntentAllocationID == nil {
		return recoveryAllocation{}, ErrInvalidPreparedRecoveryEvidence
	}
	var allocation recoveryAllocation
	result := tx.Raw(`
		SELECT id, nonce_state_id, blockchain_id, address, withdrawal_id,
		       generation, nonce::text AS nonce,
		       allocation_fencing_token AS allocation_fence,
		       withdrawal_fencing_token AS withdrawal_fence,
		       allocated_by, status, signed_at, broadcast_at
		  FROM evm_nonce_allocations
		 WHERE id = ? AND withdrawal_id = ? AND blockchain_id = ?
		 FOR UPDATE
	`, *candidate.IntentAllocationID, candidate.WithdrawalID,
		candidate.WithdrawalBlockchain).Scan(&allocation)
	if result.Error != nil {
		return recoveryAllocation{}, result.Error
	}
	if result.RowsAffected != 1 {
		return recoveryAllocation{}, ErrInvalidPreparedRecoveryEvidence
	}
	return allocation, nil
}

type recoveryReservation struct {
	ID              uuid.UUID `gorm:"column:id"`
	BlockchainID    uuid.UUID `gorm:"column:blockchain_id"`
	ChainAssetID    uuid.UUID `gorm:"column:chain_asset_id"`
	Purpose         string    `gorm:"column:purpose"`
	Generation      int64     `gorm:"column:generation"`
	WithdrawalFence int64     `gorm:"column:withdrawal_fence"`
	ReservedBy      string    `gorm:"column:reserved_by"`
}

func recoveryLockReservations(tx *gorm.DB, withdrawalID uuid.UUID) ([]recoveryReservation, error) {
	var reservations []recoveryReservation
	result := tx.Raw(`
		SELECT id, blockchain_id, chain_asset_id, purpose,
		       generation, withdrawal_fencing_token AS withdrawal_fence, reserved_by
		  FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
		 ORDER BY purpose, id
		 FOR UPDATE
	`, withdrawalID).Scan(&reservations)
	if result.Error != nil {
		return nil, result.Error
	}
	return reservations, nil
}

func recoveryStructuralEvidenceValid(
	candidate recoveryCandidate,
	allocation recoveryAllocation,
	reservations []recoveryReservation,
) bool {
	if candidate.AttemptID == uuid.Nil || candidate.AttemptToken == uuid.Nil ||
		candidate.AttemptNumber != 1 || !candidate.AttemptInitialContext ||
		candidate.IntentID == uuid.Nil || candidate.IntentProtocol != "evm" ||
		candidate.IntentAllocationID == nil || *candidate.IntentAllocationID != allocation.ID ||
		candidate.IntentBlockchainID != candidate.WithdrawalBlockchain ||
		candidate.IntentAssetID != candidate.WithdrawalAssetID ||
		candidate.IntentFence != candidate.AttemptFence ||
		candidate.WithdrawalFence != candidate.AttemptFence ||
		candidate.IntentGeneration != int64(candidate.WithdrawalAttempt) ||
		candidate.IntentSignedBy != candidate.AttemptWorker ||
		candidate.WithdrawalOwner != candidate.AttemptWorker ||
		candidate.IntentSignedAt.After(candidate.AttemptStartedAt) ||
		allocation.WithdrawalID != candidate.WithdrawalID ||
		allocation.BlockchainID != candidate.WithdrawalBlockchain ||
		allocation.Generation != candidate.IntentGeneration ||
		allocation.WithdrawalFence != candidate.AttemptFence ||
		allocation.AllocatedBy != candidate.AttemptWorker || allocation.Status != "signed" ||
		allocation.SignedAt == nil || !allocation.SignedAt.Equal(candidate.IntentSignedAt) ||
		allocation.BroadcastAt != nil || !canonicalLowerAddress(allocation.Address) ||
		len(reservations) != heldPurposes(candidate.WithdrawalKind) {
		return false
	}

	seen := map[string]bool{}
	for _, reservation := range reservations {
		if reservation.ID == uuid.Nil ||
			reservation.BlockchainID != candidate.WithdrawalBlockchain ||
			reservation.Generation != candidate.IntentGeneration ||
			reservation.WithdrawalFence != candidate.AttemptFence ||
			reservation.ReservedBy != candidate.AttemptWorker || seen[reservation.Purpose] {
			return false
		}
		seen[reservation.Purpose] = true
		if reservation.Purpose == "principal" && reservation.ChainAssetID != candidate.WithdrawalAssetID {
			return false
		}
	}
	return seen["network_fee"] && seen["principal"] == (heldPurposes(candidate.WithdrawalKind) == 2)
}

// How many holds a withdrawal signs under: a sweep its fee alone, every other kind its principal too.
func heldPurposes(kind string) int {
	if kind == string(models.WithdrawalKindSweep) {
		return 1
	}
	return 2
}

func recoveryCryptographicEvidenceValid(candidate recoveryCandidate, allocation recoveryAllocation) bool {
	if !canonicalEVMTransactionHash(candidate.IntentTxHash) ||
		len(candidate.IntentBytes) == 0 || len(candidate.IntentBytes) > recoveryMaxSignedTransactionBytes ||
		len(candidate.IntentDigest) != sha256.Size {
		return false
	}
	digest := sha256.Sum256(candidate.IntentBytes)
	if !bytes.Equal(digest[:], candidate.IntentDigest) {
		return false
	}

	decoder := json.NewDecoder(strings.NewReader(candidate.IntentIdentity))
	decoder.DisallowUnknownFields()
	var identity ProtocolIdentity
	if decoder.Decode(&identity) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return false
	}
	if !canonicalLowerAddress(identity.From) || !canonicalLowerAddress(identity.To) {
		return false
	}
	nonce, err := strconv.ParseUint(allocation.Nonce, 10, 64)
	if err != nil || identity.Nonce != nonce || identity.From != allocation.Address {
		return false
	}
	chainID, ok := new(big.Int).SetString(identity.ChainID, 10)
	if !ok {
		return false
	}
	amount, ok := new(big.Int).SetString(identity.AmountAtomic, 10)
	if !ok {
		return false
	}
	request := Request{
		ChainID: chainID, Nonce: identity.Nonce,
		Destination:  common.HexToAddress(identity.To).Hex(),
		AmountAtomic: amount, GasLimit: identity.GasLimit,
	}
	if identity.AssetContract != "" {
		contract := identity.AssetContract
		request.AssetContract = &contract
	}
	switch identity.FeeMode {
	case FeeModeLegacy:
		price, ok := new(big.Int).SetString(identity.GasPrice, 10)
		if !ok {
			return false
		}
		request.LegacyFee = &LegacyFee{GasPrice: price}
	case FeeModeEIP1559:
		tip, tipOK := new(big.Int).SetString(identity.MaxPriorityFeePerGas, 10)
		cap, capOK := new(big.Int).SetString(identity.MaxFeePerGas, 10)
		if !tipOK || !capOK {
			return false
		}
		request.EIP1559Fee = &EIP1559Fee{MaxPriorityFeePerGas: tip, MaxFeePerGas: cap}
	default:
		return false
	}
	validated, err := validateRequest(request)
	if err != nil {
		return false
	}
	verified, err := verifySignedTransaction(
		candidate.IntentBytes, common.HexToHash(candidate.IntentTxHash),
		common.HexToAddress(identity.From), validated,
	)
	return err == nil && verified.TxHash() == candidate.IntentTxHash &&
		verified.SHA256() == digest && verified.ProtocolIdentity() == identity
}

func recoveryMarkAttemptAmbiguous(
	tx *gorm.DB,
	candidate recoveryCandidate,
	evidenceValid bool,
	now time.Time,
) error {
	code, safeContext := recoveryExpiredSafeCode, recoveryExpiredAttemptContext
	if !evidenceValid {
		code, safeContext = recoveryInvalidSafeCode, recoveryInvalidAttemptContext
	}
	result := tx.Exec(`
		UPDATE outbound_broadcast_attempts
		   SET status = 'ambiguous', safe_error_code = ?, safe_context = ?::jsonb,
		       completed_at = ?, updated_at = ?
		 WHERE id = ? AND signed_transaction_intent_id = ?
		   AND withdrawal_id = ? AND status = 'started'
		   AND reconciliation_case_id IS NULL
	`, code, safeContext, now, now, candidate.AttemptID, candidate.IntentID, candidate.WithdrawalID)
	if result.Error != nil || result.RowsAffected != 1 {
		return ErrPreparedRecoveryFailed
	}
	return nil
}

func recoveryMarkAllocationRequired(
	tx *gorm.DB,
	candidate recoveryCandidate,
	allocation recoveryAllocation,
	now time.Time,
) error {
	result := tx.Exec(`
		UPDATE evm_nonce_allocations
		   SET status = 'reconciliation_required', updated_at = ?
		 WHERE id = ? AND withdrawal_id = ? AND allocation_fencing_token = ?
		   AND status = 'signed'
	`, now, allocation.ID, candidate.WithdrawalID, allocation.AllocationFence)
	if result.Error != nil || result.RowsAffected != 1 {
		return ErrPreparedRecoveryFailed
	}
	return nil
}

func recoveryInsertCase(
	tx *gorm.DB,
	candidate recoveryCandidate,
	recoveredBy string,
	evidenceValid bool,
	now time.Time,
) (uuid.UUID, error) {
	code, reason, safeContext := recoveryExpiredSafeCode, "crash_after_prepare", recoveryExpiredCaseContext
	if !evidenceValid {
		code, reason, safeContext = recoveryInvalidSafeCode, "invalid_prepared_evidence", recoveryInvalidCaseContext
	}
	caseID := uuid.NewSHA1(
		uuid.NameSpaceOID,
		[]byte("fiatless:evm:reconciliation:"+candidate.AttemptID.String()),
	)
	result := tx.Exec(`
		INSERT INTO outbound_reconciliation_cases (
			id, blockchain_id, withdrawal_id,
			signed_transaction_intent_id, broadcast_attempt_id,
			generation, reason_code, status, attempt_count, max_attempts,
			next_attempt_at, lease_fencing_token,
			last_safe_error_code, last_error_at, safe_context,
			created_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 1, ?, 'pending', 0, 20,
		          ?, 0, ?, ?, ?::jsonb, ?, ?, ?)
	`, caseID, candidate.IntentBlockchainID,
		candidate.WithdrawalID, candidate.IntentID, candidate.AttemptID,
		reason, now, code, now, safeContext, recoveredBy, now, now)
	if result.Error != nil || result.RowsAffected != 1 {
		return uuid.Nil, ErrPreparedRecoveryFailed
	}
	return caseID, nil
}

func recoveryRequestOperatorAttention(tx *gorm.DB, caseID uuid.UUID, now time.Time) error {
	result := tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'operator_attention', next_attempt_at = NULL,
		       attention_reason_code = 'invalid_prepared_evidence',
		       attention_requested_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'pending'
	`, now, now, caseID)
	if result.Error != nil || result.RowsAffected != 1 {
		return ErrPreparedRecoveryFailed
	}
	return nil
}
