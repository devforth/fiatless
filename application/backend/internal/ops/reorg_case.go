package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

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
	ErrReorgedPayoutMayLand    = errors.New("the settled Tron payout's transaction is out of the chain but may still " +
		"land: the door ends its case once the transaction's window has closed and the scanner has read deep enough " +
		"past it (the lane's absence proof); run it again then")
)

// What the merchant reads beside failed_by_operator on a settled Tron payout a reorg took.
const reorgedOutMessage = "An operator failed this payout after a chain reorganisation removed the block that held " +
	"it, once it could no longer land; nothing reached the destination, and its amount and fee are available again."

type SupersedeReorgCaseRequest struct {
	CaseID   uuid.UUID
	Operator string
	Reason   string
}

type SupersededReorgCase struct {
	CaseID       uuid.UUID
	WithdrawalID uuid.UUID
	BlockchainID uuid.UUID
	TxHash       string
	AuditEventID uuid.UUID
	// A settled Tron payout a reorg took that can land no more: it ends failed, its reversals standing.
	LandsNoMore bool
}

// Ends an outbound reorg case no lane can close and thaws what only it froze; the payout keeps what it holds. The
// schema refuses a transaction back on chain, an EVM case whose nonce is not taken, and a settled payout's case, except
// where its transaction came back with the other outcome: that case's reversals are re-debited first. A sweep's or a
// gas top-up's case is a withdrawal's case too.
func SupersedeReorgCase(
	ctx context.Context, db *gorm.DB, request SupersedeReorgCaseRequest,
) (SupersededReorgCase, error) {
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if db == nil || request.CaseID == uuid.Nil || operator == "" {
		return SupersededReorgCase{}, fmt.Errorf("%w: a case and an operator are required", ErrInvalidReorgCaseRequest)
	}
	if refusal := auditTextRefusal(operator, reason, 200); refusal != "" {
		return SupersededReorgCase{}, fmt.Errorf("%w: %s", ErrInvalidReorgCaseRequest, refusal)
	}
	var superseded SupersededReorgCase
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var reorgCase struct {
			WithdrawalID uuid.UUID `gorm:"column:withdrawal_id"`
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			Status       string    `gorm:"column:status"`
			TxHash       string    `gorm:"column:tx_hash"`
			Generation   int64     `gorm:"column:generation"`
			Former       string    `gorm:"column:former_withdrawal_status"`
			Settled      bool      `gorm:"column:settled"`
			// A Tron payout whose transaction a reorg took; absent once the lane's proof says it can land no more.
			TronReverted bool `gorm:"column:tron_reverted"`
			Absent       bool `gorm:"column:absent"`
		}
		found := tx.Raw(`
			SELECT reorg.withdrawal_id, reorg.blockchain_id, reorg.status, reorg.tx_hash, reorg.generation,
			       reorg.former_withdrawal_status, reorg.former_withdrawal_status IN ('confirmed', 'failed') AS settled,
			       EXISTS (SELECT 1 FROM tron_transaction_intents AS intent
			                WHERE intent.withdrawal_id = reorg.withdrawal_id)
			       AND EXISTS (SELECT 1 FROM chain_transactions AS reverted
			                    WHERE reverted.id = reorg.chain_transaction_id
			                      AND reverted.blockchain_id = reorg.blockchain_id AND reverted.state = 'reverted')
			           AS tron_reverted,
			       tron_signed_send_is_provably_absent(reorg.withdrawal_id, reorg.blockchain_id) AS absent
			  FROM outbound_canonical_reorg_cases AS reorg WHERE reorg.id = ? FOR UPDATE`, request.CaseID).
			Scan(&reorgCase)
		if found.Error != nil {
			return fmt.Errorf("lock the reorg case: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return ErrReorgCaseNotFound
		}
		if reorgCase.Status == string(models.OutboundCanonicalReorgStatusResolved) {
			return ErrReorgCaseResolved
		}
		landsNoMore := reorgCase.Settled && reorgCase.TronReverted
		switch {
		case landsNoMore && !reorgCase.Absent:
			return ErrReorgedPayoutMayLand
		case landsNoMore:
			if err := failPayoutReorgedOut(tx, request.CaseID, reorgCase.WithdrawalID, reorgCase.Generation,
				reorgCase.Former, operator, reason); err != nil {
				return err
			}
		case reorgCase.Settled:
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
			TxHash: reorgCase.TxHash, AuditEventID: ended.AuditEventID, LandsNoMore: landsNoMore,
		}
		return nil
	})
	if err != nil {
		return SupersededReorgCase{}, err
	}
	return superseded, nil
}

// The case's reversals stand, so the project has back what the payout charged; a confirmed payout fails, and the
// merchant hears it as any failure (again under the case's generation if a failure was announced before).
func failPayoutReorgedOut(
	tx *gorm.DB, caseID, withdrawalID uuid.UUID, generation int64, former, operator, reason string,
) error {
	if _, err := recordAuditTx(tx, auditEntry{
		Operator: operator, Action: "withdrawal.failed_after_reorg", TargetType: "withdrawal",
		TargetID: withdrawalID.String(),
		Before:   map[string]any{"status": former},
		After:    map[string]any{"status": "failed"},
		Metadata: map[string]any{"case_id": caseID.String(), "reason": reason},
	}); err != nil {
		return err
	}
	if former != string(models.WithdrawalStatusConfirmed) {
		return nil
	}
	key := "withdrawal:" + withdrawalID.String() + ":withdrawal.failed"
	var announced bool
	if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM outbox_events WHERE deduplication_key = ?)`, key).
		Scan(&announced).Error; err != nil {
		return fmt.Errorf("look for the payout's earlier failure: %w", err)
	}
	failed := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'failed', failure_code = ?, failure_message = ?, failure_retryable = FALSE,
		       completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'confirmed'`, OperatorFailedCode, reorgedOutMessage, withdrawalID)
	if failed.Error != nil {
		return fmt.Errorf("fail the payout a reorg took: %w", failed.Error)
	}
	if failed.RowsAffected != 1 {
		return outbound.ErrStateConflict
	}
	if !announced {
		return nil
	}
	if err := tx.Exec(`
		INSERT INTO outbox_events (
			id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version, payload,
			occurred_at, available_at, created_at)
		SELECT gen_random_uuid(), ?, 'payout.failed', 'withdrawal', withdrawal.id::text, 1,
		       public.withdrawal_event_payload(withdrawal), withdrawal.updated_at, withdrawal.updated_at,
		       clock_timestamp()
		  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?
		ON CONFLICT (deduplication_key) DO NOTHING`,
		key+":reorg:"+strconv.FormatInt(generation, 10), withdrawalID).Error; err != nil {
		return fmt.Errorf("announce the payout's failure again: %w", err)
	}
	return nil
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
