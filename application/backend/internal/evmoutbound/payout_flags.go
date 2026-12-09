package evmoutbound

import (
	"context"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/dbclock"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Why a broadcast payout is flagged. An operator is told; nothing is released or replaced.
const (
	underpricedPayoutCode = "max_fee_below_base_fee"
	consumedPayoutCode    = "nonce_consumed_elsewhere"
)

// Enough to close a burst of flags in one tick.
const landedFlagBatch = 16

// One case per signed payout and reason, opened straight into attention. It moves no money.
func (s *Store) flagPayout(ctx context.Context, payout broadcastPayoutCheck, owner, reason string) error {
	caseID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("fiatless:evm:payout-flag:"+reason+":"+payout.IntentID.String()))
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		opened := tx.Exec(`
			INSERT INTO outbound_reconciliation_cases (
				id, blockchain_id, withdrawal_id, signed_transaction_intent_id,
				generation, reason_code, status, created_by)
			SELECT ?, ?, ?, ?, COALESCE(max(generation), 0) + 1, ?, 'pending', ?
			  FROM outbound_reconciliation_cases
			 WHERE signed_transaction_intent_id = ?
			ON CONFLICT DO NOTHING
		`, caseID, payout.BlockchainID, payout.WithdrawalID, payout.IntentID, reason, owner, payout.IntentID)
		if opened.Error != nil {
			return fmt.Errorf("open the EVM withdrawal flag: %w", opened.Error)
		}
		// Flagged before.
		if opened.RowsAffected != 1 {
			return nil
		}
		flagged := tx.Exec(`
			UPDATE outbound_reconciliation_cases
			   SET status = 'operator_attention', next_attempt_at = NULL,
			       attention_reason_code = ?, attention_requested_at = clock_timestamp(),
			       last_safe_error_code = ?, last_error_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'pending'
		`, reason, reason, caseID)
		return requireObservedReconciliationRow(flagged, "flag the EVM withdrawal", false)
	})
}

// A flagged payout whose exact bytes landed closes its case, audited like any exit from attention.
func (s *Store) closeLandedPayoutFlags(ctx context.Context, owner string, networkIDs []uuid.UUID) error {
	allowed, err := normalizeReconciliationNetworkAllowlist(networkIDs)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var flags []landedPayoutFlag
		if err := tx.Raw(`
			SELECT reconciliation.id AS case_id, reconciliation.blockchain_id,
			       reconciliation.withdrawal_id, reconciliation.signed_transaction_intent_id,
			       reconciliation.status, reconciliation.attempt_count,
			       reconciliation.lease_fencing_token, reconciliation.last_safe_error_code,
			       reconciliation.attention_reason_code, intent.tx_hash
			  FROM outbound_reconciliation_cases AS reconciliation
			  JOIN signed_transaction_intents AS intent
			    ON intent.id = reconciliation.signed_transaction_intent_id
			   AND intent.withdrawal_id = reconciliation.withdrawal_id
			   AND intent.blockchain_id = reconciliation.blockchain_id
			 WHERE reconciliation.blockchain_id IN ?
			   AND reconciliation.status = 'operator_attention'
			   AND reconciliation.reason_code IN ?
			   AND intent.protocol = 'evm'
			   AND EXISTS (
			       SELECT 1
			         FROM chain_transactions AS landed
			        WHERE landed.blockchain_id = intent.blockchain_id
			          AND landed.tx_hash = intent.tx_hash
			          AND landed.state <> 'reverted'
			   )
			 ORDER BY reconciliation.created_at, reconciliation.id
			 LIMIT ?
			 FOR UPDATE OF reconciliation SKIP LOCKED
		`, allowed, []string{underpricedPayoutCode, consumedPayoutCode}, landedFlagBatch).Scan(&flags).Error; err != nil {
			return fmt.Errorf("find flagged EVM withdrawals that landed: %w", err)
		}
		if len(flags) == 0 {
			return nil
		}
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		for _, flag := range flags {
			if err := resolveEscalatedLandedCase(tx, flag.state(), owner, now); err != nil {
				return err
			}
		}
		return nil
	})
}

type landedPayoutFlag struct {
	CaseID            uuid.UUID `gorm:"column:case_id"`
	BlockchainID      uuid.UUID `gorm:"column:blockchain_id"`
	WithdrawalID      uuid.UUID `gorm:"column:withdrawal_id"`
	IntentID          uuid.UUID `gorm:"column:signed_transaction_intent_id"`
	Status            string    `gorm:"column:status"`
	AttemptCount      int       `gorm:"column:attempt_count"`
	Fence             int64     `gorm:"column:lease_fencing_token"`
	LastSafeErrorCode *string   `gorm:"column:last_safe_error_code"`
	AttentionCode     *string   `gorm:"column:attention_reason_code"`
	TxHash            string    `gorm:"column:tx_hash"`
}

func (flag landedPayoutFlag) state() observedReconciliationState {
	var state observedReconciliationState
	state.caseRow = reconciliationRebroadcastCaseRow{
		CaseID: flag.CaseID, BlockchainID: flag.BlockchainID, WithdrawalID: flag.WithdrawalID,
		SignedTransactionIntentID: flag.IntentID, Status: flag.Status, AttemptCount: flag.AttemptCount,
		Fence: flag.Fence, LastSafeErrorCode: flag.LastSafeErrorCode, AttentionReasonCode: flag.AttentionCode,
	}
	state.evidence.BlockchainID = flag.BlockchainID
	state.evidence.WithdrawalID = flag.WithdrawalID
	state.evidence.SignedTransactionIntentID = flag.IntentID
	state.evidence.TxHash = flag.TxHash
	return state
}
