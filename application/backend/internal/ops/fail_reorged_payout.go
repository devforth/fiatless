package ops

import (
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"gorm.io/gorm"
)

const (
	FailPayoutStands         = "payout_was_paid"
	FailPayoutPaymentReorged = "paying_transaction_reorged"

	failReorgedAuditAction = "withdrawal.failed_after_reorg"

	// What the merchant reads beside failed_by_operator.
	reorgedOutMessage = "An operator failed this payout after a chain reorganisation removed the block that held " +
		"it, once it could no longer land; nothing reached the destination, and its amount and fee are available again."
	reorgedFailedMessage = "An operator failed this payout after a chain reorganisation ran its transaction again and " +
		"it failed; nothing reached the destination, and its amount is available again."
)

// Fails a confirmed payout a reorg undid and reverses what it charged the ledger, once: its transaction landed again as
// a failure, or left the chain and is proven dead, which a transaction the payout did not sign never is. The lifecycle
// trigger checks the same and announces payout.failed.
func failReorgedPayout(
	tx *gorm.DB, door ConsoleDoor, person string, payout stuckPayout, notPaidBy []string,
) (DoorAnswer, error) {
	var settled struct {
		TxHash       string
		Reverted     bool
		Own          bool
		Dead         bool
		LandedFailed bool
	}
	if err := tx.Raw(`
		SELECT settled_on.tx_hash, settled_on.state = 'reverted' AS reverted,
		       EXISTS (SELECT 1 FROM signed_transaction_intents AS signed
		                WHERE signed.withdrawal_id = payout.id AND signed.tx_hash = settled_on.tx_hash) AS own,
		       settled_on.state = 'reverted' AND (
		           (signed_sends_are_provably_absent(payout.id, payout.blockchain_id) AND EXISTS (
		               -- Tron alone, as the lifecycle trigger
		               SELECT 1 FROM signed_transaction_intents AS signed
		                WHERE signed.withdrawal_id = payout.id AND signed.protocol = 'tron')) OR EXISTS (
		               SELECT 1 FROM evm_nonce_allocations AS allocation
		                WHERE allocation.withdrawal_id = payout.id AND allocation.status = 'confirmed'
		                  AND evm_payout_nonce_consumed_elsewhere(payout.blockchain_id, allocation.address,
		                      allocation.nonce, payout.tx_hash))) AS dead,
		       settled_on.state = 'confirmed'
		           AND withdrawal_transaction_outcome(payout.id, settled_on.id) IS FALSE AS landed_failed
		  FROM withdrawals AS payout
		  JOIN chain_transactions AS settled_on ON settled_on.id = payout.chain_transaction_id
		 WHERE payout.id = ? AND payout.kind = 'payout' AND payout.status = 'confirmed'`, payout.ID).Scan(&settled).Error; err != nil {
		return DoorAnswer{}, fmt.Errorf("read the payout's transaction: %w", err)
	}
	if settled.Reverted && !settled.Own {
		return DoorAnswer{}, &DoorRefusal{Code: FailPayoutPaymentReorged, Message: "A chain reorganisation took back the " +
			"transaction that paid this payout, and it may land again. The payout stays confirmed. Look the transaction " +
			"up on an explorer and tell the merchant what the chain shows."}
	}
	if settled.Reverted && !settled.Dead {
		return DoorAnswer{}, refuseMayLand()
	}
	if !settled.Dead && !settled.LandedFailed {
		return DoorAnswer{}, &DoorRefusal{Code: FailPayoutStands, Message: "This payout was paid: its transaction is " +
			"confirmed on chain, so it cannot be failed."}
	}
	answer, err := recordDoorAudit(tx, door, person, auditEntry{
		Action: failReorgedAuditAction, TargetType: "withdrawal", TargetID: payout.ID.String(),
		Before: map[string]any{"status": "confirmed"},
		After:  map[string]any{"status": "failed", "failure_code": OperatorFailedCode},
		Metadata: map[string]any{
			"tx_hash": settled.TxHash, "landed_failed": settled.LandedFailed, "not_paid_by": notPaidBy,
		},
	})
	if err != nil {
		return DoorAnswer{}, err
	}
	now, err := dbclock.Wall(tx)
	if err != nil {
		return DoorAnswer{}, err
	}
	roles := []models.LedgerPostingRole{models.LedgerPostingRolePrincipal, models.LedgerPostingRoleRent}
	message := reorgedFailedMessage
	if settled.Dead {
		roles, message = append(roles, models.LedgerPostingRoleNetworkFee), reorgedOutMessage
	}
	// A fee or rent that followed a later landing is reversed already: only a charge still standing goes back.
	if err := tx.Exec(`
		WITH RECURSIVE chain AS (
		    SELECT id FROM ledger_postings
		     WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement' AND role IN ?
		    UNION ALL
		    SELECT reversal.id FROM chain JOIN ledger_postings AS reversal ON reversal.reverses_posting_id = chain.id
		)
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
			role, source_type, audit_event_id, reverses_posting_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), standing.ledger_account_id, standing.blockchain_id, standing.chain_asset_id,
		       'credit', standing.amount, 'reversal', 'reversal', ?, standing.id, ?, ?, ?
		  FROM chain JOIN ledger_postings AS standing ON standing.id = chain.id AND standing.direction = 'debit'
		 WHERE NOT EXISTS (SELECT 1 FROM ledger_postings AS later WHERE later.reverses_posting_id = standing.id)`,
		payout.ID, roles, answer.AuditEventID, person, now, now).Error; err != nil {
		return DoorAnswer{}, fmt.Errorf("reverse the payout's settlement: %w", err)
	}
	return answer, payout.fail(tx, message, now)
}
