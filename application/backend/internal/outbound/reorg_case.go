package outbound

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The status reason a reorg case's freeze carries; the account guards read this exact word.
const ReorgFreezeReason = "outbound_canonical_reorg"

func IsReorgFreeze(reason *string) bool {
	return reason != nil && *reason == ReorgFreezeReason
}

// Who ends a reorg case, and why its payout no longer waits on that transaction.
type Supersession struct {
	ActorType models.AuditActorType
	Actor     string
	Code      string
	// An operator's words; a lane leaves it empty.
	Reason string
}

// Zero when the payout had no open reorg case.
type SupersededCase struct {
	CaseID       uuid.UUID
	AuditEventID uuid.UUID
}

// Ends the payout's open reorg case and thaws what only it froze. The schema admits an unsettled payout whose
// transaction is still reverted (on EVM once its nonce is proven taken), or a settled one whose transaction came back
// with the other outcome, once its reversals are re-debited.
func SupersedeReorgCase(tx *gorm.DB, withdrawalID uuid.UUID, by Supersession) (SupersededCase, error) {
	var open struct {
		ID                 uuid.UUID `gorm:"column:id"`
		Status             string    `gorm:"column:status"`
		Generation         int64     `gorm:"column:generation"`
		ChainTransactionID uuid.UUID `gorm:"column:chain_transaction_id"`
		TxHash             string    `gorm:"column:tx_hash"`
	}
	found := tx.Raw(`
		SELECT id, status, generation, chain_transaction_id, tx_hash
		  FROM outbound_canonical_reorg_cases
		 WHERE withdrawal_id = ? AND status <> 'resolved'
		   FOR UPDATE`, withdrawalID).Scan(&open)
	if found.Error != nil {
		return SupersededCase{}, fmt.Errorf("lock the payout's reorg case: %w", found.Error)
	}
	if found.RowsAffected == 0 {
		return SupersededCase{}, nil
	}
	now, err := DatabaseTime(tx)
	if err != nil {
		return SupersededCase{}, err
	}
	metadata := map[string]any{
		"case_id": open.ID.String(), "generation": open.Generation, "code": by.Code,
		"chain_transaction_id": open.ChainTransactionID.String(), "tx_hash": open.TxHash,
	}
	if by.Reason != "" {
		metadata["reason"] = by.Reason
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return SupersededCase{}, fmt.Errorf("encode the reorg case audit: %w", err)
	}
	ended := SupersededCase{CaseID: open.ID, AuditEventID: uuid.New()}
	requestID, sourceIP, userAgent := reqctx.AuditSource(tx.Statement.Context)
	if err := tx.Exec(`
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id, metadata, request_id, source_ip, user_agent,
			occurred_at, created_at
		) VALUES (?, ?, ?, 'withdrawal.canonical_reorg_superseded', 'withdrawal', ?, ?::jsonb, ?, ?::inet, ?, ?, ?)`,
		ended.AuditEventID, by.ActorType, by.Actor, withdrawalID.String(), string(encoded), requestID, sourceIP,
		userAgent, now, now).Error; err != nil {
		return SupersededCase{}, fmt.Errorf("append the reorg case audit: %w", err)
	}
	closed := tx.Exec(`
		UPDATE outbound_canonical_reorg_cases
		   SET status = 'resolved', resolved_at = ?, updated_at = ?, superseded_reason_code = ?
		 WHERE id = ? AND status = ?`, now, now, by.Code, open.ID, open.Status)
	if closed.Error != nil {
		return SupersededCase{}, fmt.Errorf("supersede the reorg case: %w", closed.Error)
	}
	if closed.RowsAffected != 1 {
		return SupersededCase{}, ErrStateConflict
	}
	if err := ThawReorgCaseAccounts(tx, open.ID, now); err != nil {
		return SupersededCase{}, err
	}
	return ended, nil
}

// A lane's absence proof: nothing it signed can land, so the case over the reorged bytes ends with the payout.
func SupersedeByProof(tx *gorm.DB, withdrawalID uuid.UUID, owner, code string) error {
	_, err := SupersedeReorgCase(tx, withdrawalID, Supersession{
		ActorType: models.AuditActorTypeWorker, Actor: owner, Code: code,
	})
	return err
}

// A payout back at an outcome it had before: the lifecycle outbox keys an event by status alone, so the outcome is
// announced again under the reorg's generation. After the row's update; a first time is the lifecycle trigger's own.
func ReannounceOutcome(
	tx *gorm.DB, withdrawalID uuid.UUID, status models.WithdrawalStatus, generation int64,
) error {
	key := "withdrawal:" + withdrawalID.String() + ":withdrawal." + string(status)
	var announced bool
	if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM outbox_events WHERE deduplication_key = ?)`, key).
		Scan(&announced).Error; err != nil {
		return fmt.Errorf("look for the payout's earlier %s: %w", status, err)
	}
	if !announced {
		return nil
	}
	if err := tx.Exec(`
		INSERT INTO outbox_events (
			id, deduplication_key, event_type, aggregate_type, aggregate_id, payload, occurred_at, created_at)
		SELECT gen_random_uuid(), ?, ?, 'withdrawal', withdrawal.id::text, public.withdrawal_event_payload(withdrawal),
		       withdrawal.updated_at, clock_timestamp()
		  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?
		ON CONFLICT (deduplication_key) DO NOTHING`,
		key+":reorg:"+strconv.FormatInt(generation, 10), "payout."+string(status), withdrawalID).Error; err != nil {
		return fmt.Errorf("announce the payout's %s again: %w", status, err)
	}
	return nil
}

// Thaws the accounts a resolved payout case fenced, except those another unresolved reorg case still owns.
func ThawReorgCaseAccounts(tx *gorm.DB, caseID uuid.UUID, now time.Time) error {
	var accounts []models.LedgerAccount
	if err := tx.Raw(`
		SELECT account.*
		  FROM ledger_accounts account
		 WHERE account.id IN (
		       SELECT fence.ledger_account_id
		         FROM outbound_canonical_reorg_account_fences fence
		        WHERE fence.case_id = ?
		 )
		 ORDER BY account.id
		 FOR UPDATE OF account
	`, caseID).Scan(&accounts).Error; err != nil {
		return fmt.Errorf("lock resolved canonical reorg accounts: %w", err)
	}
	for _, account := range accounts {
		var otherOwners int64
		if err := tx.Raw(`
			SELECT count(*)
			  FROM outbound_canonical_reorg_account_fences AS fence
			  JOIN outbound_canonical_reorg_cases AS reorg_case ON reorg_case.id = fence.case_id
			 WHERE fence.ledger_account_id = ? AND fence.case_id <> ?
			   AND reorg_case.status <> 'resolved'`,
			account.ID, caseID).Scan(&otherOwners).Error; err != nil {
			return fmt.Errorf("inspect canonical reorg account owners: %w", err)
		}
		if otherOwners != 0 {
			continue
		}
		if account.Status != models.LedgerAccountStatusFrozen || !IsReorgFreeze(account.StatusReasonCode) {
			return errors.New("resolved canonical reorg account lost its owned freeze")
		}
		update := tx.Model(&models.LedgerAccount{}).
			Where("id = ? AND status = 'frozen' AND status_reason_code = ? AND lock_version = ?",
				account.ID, *account.StatusReasonCode, account.LockVersion).
			Updates(map[string]any{
				"status":             models.LedgerAccountStatusActive,
				"status_reason_code": nil,
				"lock_version":       account.LockVersion + 1,
				"updated_at":         now,
			})
		if update.Error != nil {
			return fmt.Errorf("unfreeze resolved canonical reorg account: %w", update.Error)
		}
		if update.RowsAffected != 1 {
			return errors.New("resolved canonical reorg account changed concurrently")
		}
	}
	return nil
}
