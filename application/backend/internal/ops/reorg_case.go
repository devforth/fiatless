package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"fiatless/internal/models"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The code a case ended by this door carries.
const ReorgCaseClosedCode = "closed_by_operator"

var (
	ErrInvalidReorgCaseRequest = errors.New("invalid reorg case request")
	ErrReorgCaseNotFound       = errors.New("no such reorg case")
	ErrReorgCaseResolved       = errors.New("the reorg case is already resolved")
	// Closing it would strand its plan: the lane sends the bytes while the nonce is free and ends the plan once taken.
	ErrReorgedTopUpEndsInTheLane = errors.New(
		"a reorged EVM gas top-up whose plan is open ends in the sweep lane, not at the door")
)

type SupersedeReorgCaseRequest struct {
	CaseID   uuid.UUID
	Operator string
	Reason   string
}

// A payout's case names its withdrawal, a sweep leg's case its execution.
type SupersededReorgCase struct {
	CaseID       uuid.UUID
	WithdrawalID uuid.UUID
	ExecutionID  uuid.UUID
	BlockchainID uuid.UUID
	TxHash       string
	AuditEventID uuid.UUID
}

// Ends an outbound reorg case no lane can close and thaws what only it froze; the payout keeps what it holds. The
// schema refuses a transaction back on chain, an EVM case whose nonce is not taken, and a settled payout's case, except
// where its transaction came back with the other outcome: that case's reversals are re-debited first.
// A sweep leg's reorg case ends the same way; its leg parks for an operator.
func SupersedeReorgCase(
	ctx context.Context, db *gorm.DB, request SupersedeReorgCaseRequest,
) (SupersededReorgCase, error) {
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if db == nil || request.CaseID == uuid.Nil || operator == "" {
		return SupersededReorgCase{}, fmt.Errorf("%w: a case and an operator are required", ErrInvalidReorgCaseRequest)
	}
	if reason == "" || len(reason) > 200 || strings.IndexFunc(reason, unicode.IsControl) != -1 {
		return SupersededReorgCase{}, fmt.Errorf("%w: reason must be 1 to 200 printable characters",
			ErrInvalidReorgCaseRequest)
	}
	var superseded SupersededReorgCase
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var reorgCase struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			Status       string    `gorm:"column:status"`
			TxHash       string    `gorm:"column:tx_hash"`
			Settled      bool      `gorm:"column:settled"`
		}
		found := tx.Raw(`
			SELECT withdrawal_id, blockchain_id, status, tx_hash,
			       former_withdrawal_status IN ('confirmed', 'failed') AS settled
			  FROM outbound_canonical_reorg_cases WHERE id = ? FOR UPDATE`, request.CaseID).Scan(&reorgCase)
		if found.Error != nil {
			return fmt.Errorf("lock the reorg case: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			ended, err := supersedeSweepReorgCase(tx, request.CaseID, operator, reason)
			superseded = ended
			return err
		}
		if reorgCase.Status == string(models.OutboundCanonicalReorgStatusResolved) {
			return ErrReorgCaseResolved
		}
		if reorgCase.Settled {
			if err := restoreSettlement(tx, request.CaseID, reorgCase.WithdrawalID, operator, reason); err != nil {
				return err
			}
		}
		// A payout has one unresolved case, so this ends the one locked above.
		ended, err := outbound.SupersedeReorgCase(tx, reorgCase.WithdrawalID, outbound.Supersession{
			ActorType: models.AuditActorTypeAdminUser, Actor: operator, Code: ReorgCaseClosedCode, Reason: reason,
		})
		if err != nil {
			return err
		}
		superseded = SupersededReorgCase{
			CaseID: ended.CaseID, WithdrawalID: reorgCase.WithdrawalID, BlockchainID: reorgCase.BlockchainID,
			TxHash: reorgCase.TxHash, AuditEventID: ended.AuditEventID,
		}
		return nil
	})
	if err != nil {
		return SupersededReorgCase{}, err
	}
	return superseded, nil
}

// The leg parks first, as the case guard requires; the ledger posts sweeps from chain effects, so it needs nothing.
func supersedeSweepReorgCase(tx *gorm.DB, caseID uuid.UUID, operator, reason string) (SupersededReorgCase, error) {
	var reorgCase struct {
		ExecutionID  uuid.UUID `gorm:"column:evm_sweep_leg_execution_id"`
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
		Status       string    `gorm:"column:status"`
		Generation   int64     `gorm:"column:generation"`
		TxHash       string    `gorm:"column:tx_hash"`
	}
	found := tx.Raw(`
		SELECT evm_sweep_leg_execution_id, blockchain_id, status, generation, tx_hash
		  FROM evm_sweep_canonical_reorg_cases WHERE id = ? FOR UPDATE`, caseID).Scan(&reorgCase)
	if found.Error != nil {
		return SupersededReorgCase{}, fmt.Errorf("lock the sweep reorg case: %w", found.Error)
	}
	if found.RowsAffected != 1 {
		return SupersededReorgCase{}, ErrReorgCaseNotFound
	}
	if reorgCase.Status == string(models.EVMSweepCanonicalReorgStatusResolved) {
		return SupersededReorgCase{}, ErrReorgCaseResolved
	}
	var openTopUp bool
	if err := tx.Raw(`
		SELECT EXISTS (
		    SELECT 1
		      FROM evm_sweep_canonical_reorg_cases AS reorg_case
		      JOIN evm_sweep_leg_executions AS execution ON execution.id = reorg_case.evm_sweep_leg_execution_id
		      JOIN evm_sweep_signed_transaction_intents AS intent
		        ON intent.id = reorg_case.signed_transaction_intent_id
		      JOIN evm_sweep_fee_reservations AS reservation ON reservation.id = execution.fee_reservation_id
		     WHERE reorg_case.id = ? AND execution.kind = 'gas_top_up' AND execution.status = 'reorg_pending'
		       AND intent.protocol = 'evm' AND reservation.status = 'active')`, caseID).
		Row().Scan(&openTopUp); err != nil {
		return SupersededReorgCase{}, fmt.Errorf("read the sweep reorg case's leg: %w", err)
	}
	if openTopUp {
		return SupersededReorgCase{}, ErrReorgedTopUpEndsInTheLane
	}
	now, err := outbound.DatabaseTime(tx)
	if err != nil {
		return SupersededReorgCase{}, err
	}
	metadata, err := json.Marshal(map[string]any{
		"case_id": caseID.String(), "generation": reorgCase.Generation, "code": ReorgCaseClosedCode,
		"tx_hash": reorgCase.TxHash, "reason": reason,
	})
	if err != nil {
		return SupersededReorgCase{}, fmt.Errorf("encode the sweep reorg case audit: %w", err)
	}
	auditID := uuid.New()
	if err := tx.Exec(`
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at, created_at
		) VALUES (?, ?, ?, 'sweep.canonical_reorg_superseded', 'evm_sweep_leg_execution', ?, ?::jsonb, ?, ?)`,
		auditID, models.AuditActorTypeAdminUser, operator, reorgCase.ExecutionID.String(), string(metadata),
		now, now).Error; err != nil {
		return SupersededReorgCase{}, fmt.Errorf("append the sweep reorg case audit: %w", err)
	}
	if err := tx.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'operator_attention', attention_reason_code = ?, attention_requested_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'reorg_pending'`,
		ReorgCaseClosedCode, now, now, reorgCase.ExecutionID).Error; err != nil {
		return SupersededReorgCase{}, fmt.Errorf("park the sweep leg: %w", err)
	}
	closed := tx.Exec(`
		UPDATE evm_sweep_canonical_reorg_cases
		   SET status = 'resolved', resolved_at = ?, updated_at = ?,
		       superseded_reason_code = ?, superseded_audit_event_id = ?
		 WHERE id = ? AND status = ?`, now, now, ReorgCaseClosedCode, auditID, caseID, reorgCase.Status)
	if closed.Error != nil {
		return SupersededReorgCase{}, fmt.Errorf("supersede the sweep reorg case: %w", closed.Error)
	}
	if closed.RowsAffected != 1 {
		return SupersededReorgCase{}, outbound.ErrStateConflict
	}
	if err := outbound.ThawSweepReorgCaseAccounts(tx, caseID, now); err != nil {
		return SupersededReorgCase{}, err
	}
	return SupersededReorgCase{
		CaseID: caseID, ExecutionID: reorgCase.ExecutionID, BlockchainID: reorgCase.BlockchainID,
		TxHash: reorgCase.TxHash, AuditEventID: auditID,
	}, nil
}

// Re-debits each reversal the case left standing, so the payout's settlement stands as it did before the reorg.
func restoreSettlement(tx *gorm.DB, caseID, withdrawalID uuid.UUID, operator, reason string) error {
	now, err := outbound.DatabaseTime(tx)
	if err != nil {
		return err
	}
	metadata, err := json.Marshal(map[string]string{"case_id": caseID.String(), "reason": reason})
	if err != nil {
		return fmt.Errorf("encode the settlement restore audit: %w", err)
	}
	auditID := uuid.New()
	if err := tx.Exec(`
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at, created_at
		) VALUES (?, ?, ?, 'withdrawal.canonical_reorg_settlement_restored', 'withdrawal', ?, ?::jsonb, ?, ?)`,
		auditID, models.AuditActorTypeAdminUser, operator, withdrawalID.String(), string(metadata), now, now).
		Error; err != nil {
		return fmt.Errorf("append the settlement restore audit: %w", err)
	}
	if err := tx.Exec(`
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount,
			role, source_type, audit_event_id, reverses_posting_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), reversal.project_asset_account_id, reversal.blockchain_id, reversal.chain_asset_id,
		       'debit', reversal.amount, reversal.raw_amount, 'reversal', 'reversal', ?, reversal.id, ?, ?, ?
		  FROM outbound_canonical_reorg_posting_links AS link
		  JOIN project_asset_postings AS reversal ON reversal.id = link.posting_id
		 WHERE link.case_id = ? AND link.role = 'orphan_reversal'
		   AND NOT EXISTS (
		       SELECT 1 FROM project_asset_postings AS redebit WHERE redebit.reverses_posting_id = reversal.id)`,
		auditID, operator, now, now, caseID).Error; err != nil {
		return fmt.Errorf("re-debit the case's reversals: %w", err)
	}
	return nil
}
