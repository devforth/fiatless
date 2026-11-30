package confirmationworker

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/outbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const changedOutcomeFailure = "the transaction failed where a reorganisation included it again"

// Runs after the case's re-debits: a failure takes the principal and rent back, a success charges them again from the
// roots an earlier failure took back or the holds its failure released. The fee is re-derived after. An internal move
// takes the outcome alone: its legs and fee are chain effects, and its holds ended at settlement.
func (p *Processor) settleChangedOutcome(
	tx *gorm.DB, reorgCase models.OutboundCanonicalReorgCase, succeeded, internal bool, auditID uuid.UUID,
	now time.Time,
) error {
	status := models.WithdrawalStatusConfirmed
	updates := map[string]any{
		"status": status, "failure_code": nil, "failure_message": nil, "failure_retryable": nil,
		"completed_at": now, "updated_at": now,
	}
	if !succeeded {
		status = models.WithdrawalStatusFailed
		updates["status"], updates["failure_code"] = status, outbound.ProtocolExecutionFailed
		updates["failure_message"], updates["failure_retryable"] = changedOutcomeFailure, false
	}
	result := tx.Model(&models.Withdrawal{}).
		Where("id = ? AND status = ?", reorgCase.WithdrawalID, reorgCase.FormerWithdrawalStatus).Updates(updates)
	if result.Error != nil {
		return fmt.Errorf("give the payout its re-inclusion's outcome: %w", result.Error)
	}
	if result.RowsAffected != 1 {
		return errors.New("the re-included payout changed concurrently")
	}
	if internal {
		return nil
	}
	if succeeded {
		if err := outbound.RaiseTransferShortfall(tx, reorgCase.WithdrawalID, reorgCase.ChainTransactionID); err != nil {
			return err
		}
	}

	var roots []models.ProjectAssetPosting
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("withdrawal_id = ? AND source_type = ? AND role IN ?", reorgCase.WithdrawalID,
			models.ProjectAssetPostingSourceWithdrawalSettlement, []models.ProjectAssetPostingRole{
				models.ProjectAssetPostingRolePrincipal, models.ProjectAssetPostingRoleRent,
			}).Order("role, id").Find(&roots).Error; err != nil {
		return fmt.Errorf("load the payout's principal and rent: %w", err)
	}
	charged := map[models.ProjectAssetPostingRole]bool{}
	for _, root := range roots {
		leaf, err := lockPostingChainLeaf(tx, root)
		if err != nil {
			return err
		}
		// Re-debited, a confirmed payout's roots stand charged; an earlier failure left its own taken back.
		if (leaf.Direction == models.ProjectAssetPostingDirectionDebit) == succeeded {
			return fmt.Errorf("the payout's %s is already as its re-inclusion left it", root.Role)
		}
		if err := appendExactPostingReversal(tx, p.workerID, leaf, auditID, now); err != nil {
			return fmt.Errorf("move the payout's %s to its re-inclusion's outcome: %w", root.Role, err)
		}
		charged[root.Role] = true
	}
	if succeeded {
		if err := chargeReleasedHolds(tx, p.workerID, reorgCase, charged, now); err != nil {
			return err
		}
	}
	return announceChangedOutcome(tx, reorgCase, status, now)
}

// What a failure released and no root charges yet: the principal always, the rent as far as the re-inclusion paid it.
func chargeReleasedHolds(
	tx *gorm.DB, workerID string, reorgCase models.OutboundCanonicalReorgCase,
	charged map[models.ProjectAssetPostingRole]bool, now time.Time,
) error {
	var holds []struct {
		ID           uuid.UUID `gorm:"column:id"`
		AccountID    uuid.UUID `gorm:"column:project_asset_account_id"`
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
		Purpose      string    `gorm:"column:purpose"`
		Amount       string    `gorm:"column:amount"`
	}
	if err := tx.Raw(`
		SELECT hold.id, hold.project_asset_account_id, hold.chain_asset_id, hold.purpose, hold.amount::text AS amount
		  FROM withdrawal_reservations AS hold
		  JOIN signed_transaction_intents AS intent ON intent.id = ?
		 WHERE hold.withdrawal_id = ? AND hold.generation = intent.signing_generation
		   AND (hold.purpose = 'principal' OR hold.purpose = 'account_rent'
		        AND public.withdrawal_rent_charged(hold.withdrawal_id, ?) > 0)
		   AND hold.status = 'released' AND hold.release_reason_code = ?
		 ORDER BY hold.purpose
		 FOR UPDATE OF hold`, reorgCase.SignedTransactionIntentID, reorgCase.WithdrawalID,
		reorgCase.ChainTransactionID, outbound.ProtocolExecutionFailed).Scan(&holds).Error; err != nil {
		return fmt.Errorf("lock the holds the failure released: %w", err)
	}
	for _, hold := range holds {
		role := models.ProjectAssetPostingRolePrincipal
		amount, err := ledger.ParseExactAmount(hold.Amount)
		var code *string
		if hold.Purpose == string(models.WithdrawalReservationPurposeAccountRent) {
			role = models.ProjectAssetPostingRoleRent
			amount, code, err = outbound.ChargedRent(
				tx, reorgCase.WithdrawalID, reorgCase.ChainTransactionID, hold.ChainAssetID, hold.Amount)
		}
		if charged[role] {
			return fmt.Errorf("the payout's %s is both charged and released", role)
		}
		if err != nil {
			return fmt.Errorf("charge the re-included payout's %s: %w", role, err)
		}
		if amount.IsZero() {
			return fmt.Errorf("invalid released %s hold amount %q", hold.Purpose, hold.Amount)
		}
		posting := models.ProjectAssetPosting{
			ID: uuid.New(), ProjectAssetAccountID: hold.AccountID,
			BlockchainID: reorgCase.BlockchainID, ChainAssetID: hold.ChainAssetID,
			Direction: models.ProjectAssetPostingDirectionDebit, Amount: amount, RawAmount: amount.String(),
			Role: role, SourceType: models.ProjectAssetPostingSourceWithdrawalSettlement,
			WithdrawalID: &reorgCase.WithdrawalID, CreatedBy: workerID, EffectiveAt: now, CreatedAt: now,
		}
		if err := tx.Omit(clause.Associations).Create(&posting).Error; err != nil {
			return fmt.Errorf("charge the re-included payout's %s: %w", role, err)
		}
		consumed := tx.Exec(`
			UPDATE withdrawal_reservations
			   SET status = 'consumed', settlement_posting_id = ?, release_reason_code = ?, released_by = NULL,
			       terminal_at = ?, updated_at = ?
			 WHERE id = ? AND status = 'released'`, posting.ID, code, now, now, hold.ID)
		if consumed.Error != nil {
			return fmt.Errorf("consume the released %s hold: %w", hold.Purpose, consumed.Error)
		}
		if consumed.RowsAffected != 1 {
			return errors.New("the released hold changed concurrently")
		}
		charged[role] = true
	}
	if !charged[models.ProjectAssetPostingRolePrincipal] {
		return errors.New("a payout that succeeded on re-inclusion has no principal to charge")
	}
	return nil
}

// The lifecycle outbox keys an event by status alone, so a payout back at an outcome it had before is announced here.
func announceChangedOutcome(
	tx *gorm.DB, reorgCase models.OutboundCanonicalReorgCase, status models.WithdrawalStatus, now time.Time,
) error {
	key := "withdrawal:" + reorgCase.WithdrawalID.String() + ":withdrawal." + string(status)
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
			id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version, payload,
			occurred_at, available_at, created_at)
		SELECT gen_random_uuid(), ?, ?, 'withdrawal', withdrawal.id::text, 1, public.withdrawal_event_payload(withdrawal),
		       ?, ?, clock_timestamp()
		  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?
		ON CONFLICT (deduplication_key) DO NOTHING`,
		key+":reorg:"+strconv.FormatInt(reorgCase.Generation, 10), "payout."+string(status),
		now, now, reorgCase.WithdrawalID).Error; err != nil {
		return fmt.Errorf("announce the payout's %s again: %w", status, err)
	}
	return nil
}
