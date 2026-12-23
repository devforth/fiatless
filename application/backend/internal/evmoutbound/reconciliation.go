package evmoutbound

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	maxReconciliationLeaseDuration = 5 * time.Minute
	maxReconciliationRetryDelay    = 24 * time.Hour

	reconciliationLeaseExpiredCode = "reconciliation_lease_expired"
	reconciliationExhaustedCode    = "reconciliation_attempts_exhausted"
	reconciliationInvalidCode      = "reconciliation_evidence_invalid"
)

// Back-pressure, not a delivery: nothing was sent, so the claim is refunded and never escalates.
var refundedReconciliationCodes = map[string]bool{
	reconciliationFeeBelowBaseCode:      true,
	reconciliationLookupFailedCode:      true,
	reconciliationNonceLookupFailedCode: true,
}

var (
	ErrNoReconciliationWork      = errors.New("no ready EVM reconciliation work")
	ErrReconciliationLeaseLost   = errors.New("EVM reconciliation lease lost")
	ErrReconciliationEscalated   = errors.New("EVM reconciliation escalated to operator attention")
	ErrInvalidReconciliationWork = errors.New("invalid EVM reconciliation request")
)

// String formatting omits the signed bytes.
type ReconciliationLease struct {
	CaseID                     uuid.UUID
	BlockchainID               uuid.UUID
	WithdrawalID               uuid.UUID
	SignedTransactionIntentID  uuid.UUID
	OriginalBroadcastAttemptID uuid.UUID
	WithdrawalFencingToken     int64

	Owner        string
	FencingToken int64
	AttemptCount int
	MaxAttempts  int
	AcquiredAt   time.Time
	ExpiresAt    time.Time

	TxHash     string
	ProviderID string
	// The address the bytes must be signed by (reconciliationEvidenceRow.SenderAddress).
	SenderAddress string

	signedTransactionBytes []byte
}

func (lease ReconciliationLease) SignedTransactionBytes() []byte {
	return bytes.Clone(lease.signedTransactionBytes)
}

func (lease ReconciliationLease) String() string {
	return fmt.Sprintf(
		"ReconciliationLease{case=%s intent=%s attempt=%s tx_hash=%s provider=%s owner=%s fence=%d attempt_count=%d/%d acquired_at=%s expires_at=%s signed_bytes=[REDACTED]}",
		lease.CaseID, lease.SignedTransactionIntentID, lease.OriginalBroadcastAttemptID,
		lease.TxHash, lease.ProviderID, lease.Owner, lease.FencingToken,
		lease.AttemptCount, lease.MaxAttempts, lease.AcquiredAt.Format(time.RFC3339Nano),
		lease.ExpiresAt.Format(time.RFC3339Nano),
	)
}

func (lease ReconciliationLease) GoString() string { return lease.String() }

type reconciliationEvidenceRow struct {
	CaseID                     uuid.UUID  `gorm:"column:case_id"`
	BlockchainID               uuid.UUID  `gorm:"column:blockchain_id"`
	WithdrawalID               uuid.UUID  `gorm:"column:withdrawal_id"`
	SignedTransactionIntentID  uuid.UUID  `gorm:"column:signed_transaction_intent_id"`
	OriginalBroadcastAttemptID *uuid.UUID `gorm:"column:original_broadcast_attempt_id"`
	Status                     string     `gorm:"column:status"`
	AttemptCount               int        `gorm:"column:attempt_count"`
	MaxAttempts                int        `gorm:"column:max_attempts"`
	LeaseOwner                 *string    `gorm:"column:lease_owner"`
	LeaseFencingToken          int64      `gorm:"column:lease_fencing_token"`
	LeaseExpiresAt             *time.Time `gorm:"column:lease_expires_at"`
	IntentProtocol             string     `gorm:"column:intent_protocol"`
	TxHash                     string     `gorm:"column:tx_hash"`
	SignedTransactionBytes     []byte     `gorm:"column:signed_transaction_bytes"`
	SignedTransactionSHA256    []byte     `gorm:"column:signed_transaction_sha256"`
	WithdrawalFencingToken     int64      `gorm:"column:withdrawal_fencing_token"`
	ProviderID                 *string    `gorm:"column:provider_id"`
	OriginalAttemptStatus      *string    `gorm:"column:original_attempt_status"`
	OriginalAttemptDeferred    bool       `gorm:"column:original_attempt_deferred"`
	Kind                       string     `gorm:"column:kind"`
	// What the bytes must be signed by, lowercase: a sweep's deposit address, every other kind the treasury.
	SenderAddress string `gorm:"column:sender_address"`
}

type claimedReconciliationRow struct {
	CaseID        uuid.UUID `gorm:"column:case_id"`
	Owner         string    `gorm:"column:lease_owner"`
	Fence         int64     `gorm:"column:lease_fencing_token"`
	AttemptCount  int       `gorm:"column:attempt_count"`
	MaxAttempts   int       `gorm:"column:max_attempts"`
	LeaseAcquired time.Time `gorm:"column:lease_acquired_at"`
	LeaseExpires  time.Time `gorm:"column:lease_expires_at"`
}

// An empty allowlist is invalid; it must never widen to every EVM network.
func (s *Store) ClaimReconciliationForNetworks(
	ctx context.Context,
	owner string,
	leaseDuration time.Duration,
	networkIDs []uuid.UUID,
) (ReconciliationLease, error) {
	allowed, err := normalizeReconciliationNetworkAllowlist(networkIDs)
	if err != nil {
		return ReconciliationLease{}, err
	}
	return s.claimReconciliation(ctx, owner, leaseDuration, allowed)
}

func (s *Store) claimReconciliation(
	ctx context.Context,
	owner string,
	leaseDuration time.Duration,
	networkIDs []uuid.UUID,
) (ReconciliationLease, error) {
	if !validReconciliationOwner(owner) || !validReconciliationLeaseDuration(leaseDuration) {
		return ReconciliationLease{}, ErrInvalidReconciliationWork
	}
	var claimed ReconciliationLease
	var escalation bool
	var poisoned *quarantine.Item
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		evidence, found, err := selectReconciliationCandidate(tx, networkIDs)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		poisoned = &quarantine.Item{
			Lane: quarantine.Reconciliation, ID: evidence.CaseID, BlockchainID: evidence.BlockchainID,
		}

		if !validReconciliationEvidence(evidence) {
			if err := escalateReconciliation(tx, evidence, reconciliationInvalidCode); err != nil {
				return err
			}
			escalation = true
			return nil
		}
		if evidence.AttemptCount >= evidence.MaxAttempts {
			if err := escalateReconciliation(tx, evidence, reconciliationExhaustedCode); err != nil {
				return err
			}
			escalation = true
			return nil
		}
		if evidence.Status == "running" {
			if err := recoverExpiredReconciliation(tx, evidence); err != nil {
				return err
			}
		}

		claimRow, err := claimReadyReconciliation(tx, evidence.CaseID, owner, leaseDuration)
		if err != nil {
			return err
		}
		claimed = reconciliationLease(evidence, claimRow)
		return quarantine.Clear(tx, quarantine.Reconciliation, nil, evidence.CaseID)
	})
	if err := failReconciliationCase(s.db.WithContext(ctx), poisoned, "reconciliation_claim_refused", err); err != nil {
		return ReconciliationLease{}, err
	}
	if escalation {
		return ReconciliationLease{}, ErrReconciliationEscalated
	}
	if claimed.CaseID == uuid.Nil {
		return ReconciliationLease{}, ErrNoReconciliationWork
	}
	return claimed, nil
}

// A case whose own transaction rolled back is counted apart, or it heads every claim of its network forever.
func failReconciliationCase(db *gorm.DB, poisoned *quarantine.Item, code string, err error) error {
	if err == nil || poisoned == nil || errors.Is(err, ErrNothingLanded) ||
		errors.Is(err, ErrReconciliationLeaseLost) || quarantine.Transient(err) {
		return err
	}
	if failErr := quarantine.Fail(db, *poisoned, quarantine.Code(code, err)); failErr != nil {
		return errors.Join(err, failErr)
	}
	return err
}

func normalizeReconciliationNetworkAllowlist(networkIDs []uuid.UUID) ([]uuid.UUID, error) {
	if len(networkIDs) == 0 {
		return nil, ErrInvalidReconciliationWork
	}
	allowed := make([]uuid.UUID, 0, len(networkIDs))
	seen := make(map[uuid.UUID]struct{}, len(networkIDs))
	for _, networkID := range networkIDs {
		if networkID == uuid.Nil {
			return nil, ErrInvalidReconciliationWork
		}
		if _, duplicate := seen[networkID]; duplicate {
			continue
		}
		seen[networkID] = struct{}{}
		allowed = append(allowed, networkID)
	}
	return allowed, nil
}

// Reloads evidence from PostgreSQL rather than trusting the caller's copy.
func (s *Store) RenewReconciliation(
	ctx context.Context,
	lease ReconciliationLease,
	leaseDuration time.Duration,
) (ReconciliationLease, error) {
	if !validReconciliationLeaseToken(lease) || !validReconciliationLeaseDuration(leaseDuration) {
		return ReconciliationLease{}, ErrInvalidReconciliationWork
	}

	var renewed ReconciliationLease
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row claimedReconciliationRow
		result := tx.Raw(`
			UPDATE outbound_reconciliation_cases
			   SET lease_expires_at = GREATEST(
			           lease_expires_at,
			           clock_timestamp() + (? * INTERVAL '1 microsecond')
			       ),
			       updated_at = clock_timestamp()
			 WHERE id = ?
			   AND status = 'running'
			   AND lease_owner = ?
			   AND lease_fencing_token = ?
			   AND lease_expires_at > clock_timestamp()
			 RETURNING id AS case_id, lease_owner, lease_fencing_token,
			           attempt_count, max_attempts, lease_acquired_at, lease_expires_at
		`, leaseDuration.Microseconds(), lease.CaseID, lease.Owner, lease.FencingToken).Scan(&row)
		if result.Error != nil {
			return fmt.Errorf("renew EVM reconciliation lease: %w", result.Error)
		}
		if result.RowsAffected != 1 || row.CaseID == uuid.Nil {
			return ErrReconciliationLeaseLost
		}

		evidence, found, err := loadReconciliationEvidence(tx, row.CaseID)
		if err != nil {
			return err
		}
		if !found || !validReconciliationEvidence(evidence) {
			return ErrReconciliationLeaseLost
		}
		renewed = reconciliationLease(evidence, row)
		return nil
	})
	if err != nil {
		return ReconciliationLease{}, err
	}
	return renewed, nil
}

func (s *Store) RetryReconciliation(
	ctx context.Context,
	lease ReconciliationLease,
	delay time.Duration,
	safeErrorCode string,
) error {
	if !validReconciliationLeaseToken(lease) || delay < 0 ||
		(delay > 0 && delay.Microseconds() == 0) ||
		delay > maxReconciliationRetryDelay || !validSafeCode(safeErrorCode) {
		return ErrInvalidReconciliationWork
	}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		state, found, err := lockReconciliationState(tx, lease.CaseID)
		if err != nil {
			return err
		}
		if !found || state.Fence != lease.FencingToken {
			return ErrReconciliationLeaseLost
		}
		if retryReplayMatches(state, safeErrorCode) {
			return nil
		}
		if state.Status != "running" || state.Owner == nil || *state.Owner != lease.Owner || !state.Live {
			return ErrReconciliationLeaseLost
		}
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		refund := 0
		if refundedReconciliationCodes[safeErrorCode] {
			refund = 1
		} else if state.AttemptCount >= state.MaxAttempts {
			escalated := escalateRunningReconciliation(tx, lease.CaseID, lease.Owner, lease.FencingToken,
				safeErrorCode, reconciliationExhaustedCode, now)
			return requireReconciliationRebroadcastRow(escalated, "escalate exhausted EVM reconciliation", true)
		}
		retried := retryRunningReconciliation(tx, lease.CaseID, lease.Owner, lease.FencingToken, refund, delay,
			safeErrorCode, now)
		return requireReconciliationRebroadcastRow(retried, "retry EVM reconciliation safely", true)
	})
}

func selectReconciliationCandidate(
	tx *gorm.DB,
	networkIDs []uuid.UUID,
) (reconciliationEvidenceRow, bool, error) {
	var row reconciliationEvidenceRow
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (
			SELECT clock_timestamp() AS now
		)
		SELECT reconciliation.id AS case_id,
		       reconciliation.blockchain_id,
		       reconciliation.withdrawal_id,
		       reconciliation.signed_transaction_intent_id,
		       reconciliation.broadcast_attempt_id AS original_broadcast_attempt_id,
		       reconciliation.status,
		       reconciliation.attempt_count,
		       reconciliation.max_attempts,
		       reconciliation.lease_owner,
		       reconciliation.lease_fencing_token,
		       reconciliation.lease_expires_at,
		       intent.protocol AS intent_protocol,
		       intent.tx_hash,
		       intent.signed_transaction_bytes,
		       intent.signed_transaction_sha256,
		       intent.withdrawal_fencing_token,
		       attempt.provider AS provider_id,
		       attempt.status AS original_attempt_status,
		       attempt.safe_context =
		           '{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"canonical_send_deferred"}'::jsonb
		           AS original_attempt_deferred,
		       withdrawal.kind,
		       `+laneAddress("withdrawal")+` AS sender_address
		  FROM outbound_reconciliation_cases AS reconciliation
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = reconciliation.signed_transaction_intent_id
		   AND intent.withdrawal_id = reconciliation.withdrawal_id
		   AND intent.blockchain_id = reconciliation.blockchain_id
		  JOIN withdrawals AS withdrawal
		    ON withdrawal.id = intent.withdrawal_id
		   AND withdrawal.blockchain_id = intent.blockchain_id
		   AND withdrawal.chain_asset_id = intent.chain_asset_id
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = reconciliation.blockchain_id
		  JOIN chain_sync_checkpoints AS checkpoint
		    ON checkpoint.blockchain_id = reconciliation.blockchain_id
		   AND checkpoint.stream = 'live:evm:canonical:v1'
		   AND `+sqlfrag.HealthyCheckpoint+`
		  LEFT JOIN outbound_broadcast_attempts AS attempt
		    ON attempt.id = reconciliation.broadcast_attempt_id
		   AND attempt.signed_transaction_intent_id = reconciliation.signed_transaction_intent_id
		   AND attempt.withdrawal_id = reconciliation.withdrawal_id
		   AND attempt.blockchain_id = reconciliation.blockchain_id
		 CROSS JOIN db_time
		 WHERE intent.protocol = 'evm'
		   AND reconciliation.blockchain_id IN ?
		   AND `+quarantine.Filter("reconciliation.id", "", quarantine.Reconciliation)+`
		   AND (
		       (reconciliation.status IN ('pending', 'retry') AND
		        reconciliation.next_attempt_at <= db_time.now) OR
		       (reconciliation.status = 'running' AND
		        reconciliation.lease_expires_at <= db_time.now)
		   )
		 ORDER BY CASE WHEN reconciliation.status = 'running' THEN 0 ELSE 1 END,
		          COALESCE(reconciliation.lease_expires_at, reconciliation.next_attempt_at),
		          reconciliation.created_at,
		          reconciliation.id
		 FOR UPDATE OF reconciliation SKIP LOCKED
		 LIMIT 1
	`, networkIDs).Scan(&row)
	if result.Error != nil {
		return reconciliationEvidenceRow{}, false, fmt.Errorf("select EVM reconciliation candidate: %w", result.Error)
	}
	return row, result.RowsAffected == 1 && row.CaseID != uuid.Nil, nil
}

func loadReconciliationEvidence(tx *gorm.DB, caseID uuid.UUID) (reconciliationEvidenceRow, bool, error) {
	var row reconciliationEvidenceRow
	result := tx.Raw(`
		SELECT reconciliation.id AS case_id,
		       reconciliation.blockchain_id,
		       reconciliation.withdrawal_id,
		       reconciliation.signed_transaction_intent_id,
		       reconciliation.broadcast_attempt_id AS original_broadcast_attempt_id,
		       reconciliation.status,
		       reconciliation.attempt_count,
		       reconciliation.max_attempts,
		       reconciliation.lease_owner,
		       reconciliation.lease_fencing_token,
		       reconciliation.lease_expires_at,
		       intent.protocol AS intent_protocol,
		       intent.tx_hash,
		       intent.signed_transaction_bytes,
		       intent.signed_transaction_sha256,
		       intent.withdrawal_fencing_token,
		       attempt.provider AS provider_id,
		       attempt.status AS original_attempt_status,
		       attempt.safe_context =
		           '{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"canonical_send_deferred"}'::jsonb
		           AS original_attempt_deferred,
		       withdrawal.kind,
		       `+laneAddress("withdrawal")+` AS sender_address
		  FROM outbound_reconciliation_cases AS reconciliation
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = reconciliation.signed_transaction_intent_id
		   AND intent.withdrawal_id = reconciliation.withdrawal_id
		   AND intent.blockchain_id = reconciliation.blockchain_id
		  JOIN withdrawals AS withdrawal ON withdrawal.id = reconciliation.withdrawal_id
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = reconciliation.blockchain_id
		  LEFT JOIN outbound_broadcast_attempts AS attempt
		    ON attempt.id = reconciliation.broadcast_attempt_id
		   AND attempt.signed_transaction_intent_id = reconciliation.signed_transaction_intent_id
		   AND attempt.withdrawal_id = reconciliation.withdrawal_id
		   AND attempt.blockchain_id = reconciliation.blockchain_id
		 WHERE reconciliation.id = ?
	`, caseID).Scan(&row)
	if result.Error != nil {
		return reconciliationEvidenceRow{}, false, fmt.Errorf("load immutable EVM reconciliation evidence: %w", result.Error)
	}
	return row, result.RowsAffected == 1 && row.CaseID != uuid.Nil, nil
}

func validReconciliationEvidence(row reconciliationEvidenceRow) bool {
	if row.CaseID == uuid.Nil || row.BlockchainID == uuid.Nil ||
		row.WithdrawalID == uuid.Nil || row.SignedTransactionIntentID == uuid.Nil ||
		row.OriginalBroadcastAttemptID == nil || *row.OriginalBroadcastAttemptID == uuid.Nil ||
		row.IntentProtocol != "evm" || row.WithdrawalFencingToken <= 0 ||
		row.ProviderID == nil || !providerIDPattern.MatchString(*row.ProviderID) ||
		row.OriginalAttemptStatus == nil ||
		(*row.OriginalAttemptStatus != "ambiguous" &&
			(*row.OriginalAttemptStatus != "rejected" || !row.OriginalAttemptDeferred)) ||
		!canonicalEVMTransactionHash(row.TxHash) || len(row.SignedTransactionSHA256) != sha256.Size ||
		len(row.SignedTransactionBytes) == 0 {
		return false
	}
	digest := sha256.Sum256(row.SignedTransactionBytes)
	if !bytes.Equal(digest[:], row.SignedTransactionSHA256) {
		return false
	}
	var transaction types.Transaction
	if err := transaction.UnmarshalBinary(row.SignedTransactionBytes); err != nil {
		return false
	}
	return strings.ToLower(transaction.Hash().Hex()) == row.TxHash
}

func recoverExpiredReconciliation(tx *gorm.DB, row reconciliationEvidenceRow) error {
	result := tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'retry',
		       next_attempt_at = clock_timestamp(),
		       lease_owner = NULL,
		       lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       last_safe_error_code = ?,
		       last_error_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ?
		   AND status = 'running'
		   AND lease_fencing_token = ?
		   AND lease_expires_at <= clock_timestamp()
	`, reconciliationLeaseExpiredCode, row.CaseID, row.LeaseFencingToken)
	if result.Error != nil {
		return fmt.Errorf("recover expired EVM reconciliation lease: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrReconciliationLeaseLost
	}
	return nil
}

func claimReadyReconciliation(
	tx *gorm.DB,
	caseID uuid.UUID,
	owner string,
	leaseDuration time.Duration,
) (claimedReconciliationRow, error) {
	var row claimedReconciliationRow
	result := tx.Raw(`
		WITH db_time AS MATERIALIZED (
			SELECT clock_timestamp() AS now
		)
		UPDATE outbound_reconciliation_cases AS reconciliation
		   SET status = 'running',
		       attempt_count = reconciliation.attempt_count + 1,
		       next_attempt_at = NULL,
		       last_attempt_at = db_time.now,
		       lease_owner = ?,
		       lease_acquired_at = db_time.now,
		       lease_expires_at = db_time.now + (? * INTERVAL '1 microsecond'),
		       lease_fencing_token = reconciliation.lease_fencing_token + 1,
		       updated_at = db_time.now
		  FROM db_time
		 WHERE reconciliation.id = ?
		   AND reconciliation.status IN ('pending', 'retry')
		   AND reconciliation.next_attempt_at <= db_time.now
		   AND reconciliation.attempt_count < reconciliation.max_attempts
		 RETURNING reconciliation.id AS case_id,
		           reconciliation.lease_owner,
		           reconciliation.lease_fencing_token,
		           reconciliation.attempt_count,
		           reconciliation.max_attempts,
		           reconciliation.lease_acquired_at,
		           reconciliation.lease_expires_at
	`, owner, leaseDuration.Microseconds(), caseID).Scan(&row)
	if result.Error != nil {
		return claimedReconciliationRow{}, fmt.Errorf("claim ready EVM reconciliation: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.CaseID == uuid.Nil {
		return claimedReconciliationRow{}, ErrReconciliationLeaseLost
	}
	return row, nil
}

func escalateReconciliation(tx *gorm.DB, row reconciliationEvidenceRow, safeCode string) error {
	result := tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'operator_attention',
		       next_attempt_at = NULL,
		       lease_owner = NULL,
		       lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       last_safe_error_code = ?,
		       last_error_at = clock_timestamp(),
		       attention_reason_code = ?,
		       attention_requested_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ?
		   AND status = ?
		   AND lease_fencing_token = ?
	`, safeCode, safeCode, row.CaseID, row.Status, row.LeaseFencingToken)
	if result.Error != nil {
		return fmt.Errorf("escalate EVM reconciliation safely: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return ErrReconciliationLeaseLost
	}
	return nil
}

type lockedReconciliationState struct {
	CaseID          uuid.UUID  `gorm:"column:case_id"`
	Status          string     `gorm:"column:status"`
	Owner           *string    `gorm:"column:lease_owner"`
	Fence           int64      `gorm:"column:lease_fencing_token"`
	AttemptCount    int        `gorm:"column:attempt_count"`
	MaxAttempts     int        `gorm:"column:max_attempts"`
	Live            bool       `gorm:"column:lease_live"`
	LastSafeCode    *string    `gorm:"column:last_safe_error_code"`
	NextAttemptAt   *time.Time `gorm:"column:next_attempt_at"`
	AttentionReason *string    `gorm:"column:attention_reason_code"`
}

func lockReconciliationState(
	tx *gorm.DB,
	caseID uuid.UUID,
) (lockedReconciliationState, bool, error) {
	var state lockedReconciliationState
	result := tx.Raw(`
		SELECT id AS case_id, status, lease_owner, lease_fencing_token,
		       attempt_count, max_attempts,
		       COALESCE(lease_expires_at > clock_timestamp(), false) AS lease_live,
		       last_safe_error_code, next_attempt_at, attention_reason_code
		  FROM outbound_reconciliation_cases
		 WHERE id = ?
		 FOR UPDATE
	`, caseID).Scan(&state)
	if result.Error != nil {
		return lockedReconciliationState{}, false, fmt.Errorf("lock EVM reconciliation state: %w", result.Error)
	}
	return state, result.RowsAffected == 1, nil
}

func retryReplayMatches(state lockedReconciliationState, safeCode string) bool {
	if state.LastSafeCode == nil || *state.LastSafeCode != safeCode {
		return false
	}
	if state.Status == "retry" {
		return state.Owner == nil && state.NextAttemptAt != nil
	}
	return state.Status == "operator_attention" && state.Owner == nil &&
		state.AttemptCount >= state.MaxAttempts && state.AttentionReason != nil &&
		*state.AttentionReason == reconciliationExhaustedCode
}

// refund is the attempts given back: 1 for a claim that sent nothing. A replay compares the times it stamps with the
// attempt's completed_at.
func retryRunningReconciliation(
	tx *gorm.DB,
	caseID uuid.UUID,
	owner string,
	fence int64,
	refund int,
	delay time.Duration,
	safeErrorCode string,
	now time.Time,
) *gorm.DB {
	return tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'retry',
		       attempt_count = attempt_count - ?,
		       next_attempt_at = CAST(? AS timestamptz) + (? * INTERVAL '1 microsecond'),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_safe_error_code = ?, last_error_at = ?, updated_at = ?
		 WHERE id = ?
		   AND status = 'running'
		   AND lease_owner = ?
		   AND lease_fencing_token = ?
		   AND lease_expires_at > clock_timestamp()
	`, refund, now, delay.Microseconds(), safeErrorCode, now, now, caseID, owner, fence)
}

// A replay compares these times with the attempt's completed_at, which the caller stamped with the same now.
func escalateRunningReconciliation(
	tx *gorm.DB,
	caseID uuid.UUID,
	owner string,
	fence int64,
	safeErrorCode, attentionCode string,
	now time.Time,
) *gorm.DB {
	return tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'operator_attention', next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_safe_error_code = ?, last_error_at = ?,
		       attention_reason_code = ?, attention_requested_at = ?, updated_at = ?
		 WHERE id = ?
		   AND status = 'running'
		   AND lease_owner = ?
		   AND lease_fencing_token = ?
		   AND lease_expires_at > clock_timestamp()
	`, safeErrorCode, now, attentionCode, now, now, caseID, owner, fence)
}

// A replay compares resolved_at with the broadcast time the caller stamped with the same now.
func resolveRunningReconciliationCase(
	tx *gorm.DB,
	caseID uuid.UUID,
	owner string,
	fence int64,
	resolutionCode string,
	now time.Time,
) *gorm.DB {
	return tx.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'resolved', next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       resolution_code = ?, resolution_actor_id = ?, resolved_at = ?, updated_at = ?
		 WHERE id = ?
		   AND status = 'running'
		   AND lease_owner = ?
		   AND lease_fencing_token = ?
		   AND lease_expires_at > clock_timestamp()
	`, resolutionCode, owner, now, now, caseID, owner, fence)
}

func reconciliationLease(
	evidence reconciliationEvidenceRow,
	claimed claimedReconciliationRow,
) ReconciliationLease {
	return ReconciliationLease{
		CaseID: evidence.CaseID, BlockchainID: evidence.BlockchainID, WithdrawalID: evidence.WithdrawalID,
		SignedTransactionIntentID:  evidence.SignedTransactionIntentID,
		OriginalBroadcastAttemptID: *evidence.OriginalBroadcastAttemptID,
		WithdrawalFencingToken:     evidence.WithdrawalFencingToken,
		Owner:                      claimed.Owner, FencingToken: claimed.Fence,
		AttemptCount: claimed.AttemptCount, MaxAttempts: claimed.MaxAttempts,
		AcquiredAt: claimed.LeaseAcquired.UTC(), ExpiresAt: claimed.LeaseExpires.UTC(),
		TxHash: evidence.TxHash, ProviderID: *evidence.ProviderID, SenderAddress: evidence.SenderAddress,
		signedTransactionBytes: bytes.Clone(evidence.SignedTransactionBytes),
	}
}

func validReconciliationOwner(owner string) bool {
	if owner == "" || owner != strings.TrimSpace(owner) || len(owner) > 255 {
		return false
	}
	for index, character := range owner {
		if (character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') ||
			(index > 0 && (character == '.' || character == '_' || character == '-')) {
			continue
		}
		return false
	}
	return true
}

func validReconciliationLeaseDuration(duration time.Duration) bool {
	return duration.Microseconds() > 0 && duration <= maxReconciliationLeaseDuration
}

func validReconciliationLeaseToken(lease ReconciliationLease) bool {
	return lease.CaseID != uuid.Nil && validReconciliationOwner(lease.Owner) && lease.FencingToken > 0
}
