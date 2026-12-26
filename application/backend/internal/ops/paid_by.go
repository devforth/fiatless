package ops

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// The reason on every row the door moves.
	PaidPayoutCode      = "paid_by_another_transaction"
	paidByConsoleAction = "admin_console.withdrawals.paid_by"
	paidByAuditAction   = "withdrawal.confirmed_on_the_transaction_that_paid_it"

	// Why the door refused.
	PaidByNotConfirmed = "transaction_not_confirmed"
	PaidByOwnSend      = "transaction_is_the_payouts_own"
	PaidByOwnUnclear   = "own_transaction_landed"
	PaidByNotThis      = "transaction_does_not_pay_this_payout"
)

type PaidByRequest struct {
	WithdrawalID uuid.UUID
	TxHash       string
	ConsoleDoor
}

type PaidPayout struct {
	WithdrawalID uuid.UUID `json:"payout_id"`
	NetworkID    uuid.UUID `json:"network_id"`
	TxHash       string    `json:"tx_hash"`
	// confirmed; or, for the payout's own transaction, the status its lane settles it from in a minute.
	Status string `json:"status"`
	// The transaction's treasury movements this door posted; none when the ledger already counted them.
	PostedEffects int64 `json:"posted_effects"`
	ReleasedHolds int64 `json:"released_holds"`
	DoorAnswer
}

// Confirms a payout on the transaction that paid it, once nothing the payout signed can land. For the payout's own
// transaction whose transfer reads short or unclear, it rules that it paid, and the payout's lane settles it.
func PayoutPaidBy(ctx context.Context, db *gorm.DB, request PaidByRequest) (PaidPayout, error) {
	door, err := request.ConsoleDoor.checked()
	if err != nil {
		return PaidPayout{}, err
	}
	request.ConsoleDoor, request.TxHash = door, strings.TrimSpace(request.TxHash)
	if db == nil || request.WithdrawalID == uuid.Nil || request.TxHash == "" {
		return PaidPayout{}, fmt.Errorf("%w: a payout and the hash of the transaction that paid it are required",
			ErrInvalidConsoleDoor)
	}
	var paid PaidPayout
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// First, as every door the recovery reads: one begun or accepted beside this one waits, or it waits.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock_shared(` + recoveryLock + `)`).Error; err != nil {
			return fmt.Errorf("serialize with the recovery: %w", err)
		}
		// Not "tx_hash": the console's trail redacts any key naming a hash.
		person, err := ConsoleDoorActor(tx, paidByConsoleAction, request.WithdrawalID.String(), door,
			map[string]any{"transaction": request.TxHash, "reason": door.Reason}, paidByAuditAction)
		if err != nil {
			return err
		}
		paid, err = confirmPaidPayout(tx, request, person)
		return err
	})
	if err != nil {
		return PaidPayout{}, err
	}
	return paid, nil
}

type payingTransaction struct {
	ID     uuid.UUID
	TxHash string
	State  string
}

// Hashes are stored lower case, XRPL's upper case, Solana's as they are. Three ? for the hash a person gave.
const hashAsGiven = `tx_hash IN (?, lower(?), upper(?))`

// Locks the transaction a person says paid the payout, before the payout is read: of two persons who end two payouts on
// one transfer, here or by recovery-match-payout, the second then sees the first one's. Empty for an unknown one.
func lockPayingTransaction(tx *gorm.DB, withdrawalID uuid.UUID, txHash string) (payingTransaction, error) {
	var paying payingTransaction
	if err := tx.Raw(`
		SELECT id, tx_hash, state FROM chain_transactions
		 WHERE blockchain_id = (SELECT blockchain_id FROM withdrawals WHERE id = ? AND kind = 'payout')
		   AND `+hashAsGiven+`
		   FOR NO KEY UPDATE`, withdrawalID, txHash, txHash, txHash).Scan(&paying).Error; err != nil {
		return payingTransaction{}, fmt.Errorf("lock the paying transaction: %w", err)
	}
	return paying, nil
}

func confirmPaidPayout(tx *gorm.DB, request PaidByRequest, person string) (PaidPayout, error) {
	paying, err := lockPayingTransaction(tx, request.WithdrawalID, request.TxHash)
	if err != nil {
		return PaidPayout{}, err
	}
	payout, err := lockStuckPayout(tx, request.WithdrawalID)
	if err != nil {
		return PaidPayout{}, err
	}
	if payout.Kind != "payout" {
		return PaidPayout{}, fmt.Errorf("%w: %s is a transfer of Fiatless's own, not a payout", ErrConsoleDoorNotFound, payout.ID)
	}
	if payout.Status == "confirmed" || payout.Status == "failed" {
		return PaidPayout{}, &DoorRefusal{Code: PayoutEnded, Message: "This payout is already " + payout.Status + "."}
	}
	if err := payout.refuseInFlight(); err != nil {
		return PaidPayout{}, err
	}
	if paying.State != "confirmed" {
		return PaidPayout{}, &DoorRefusal{Code: PaidByNotConfirmed, Message: "Fiatless has seen no confirmed transaction " +
			"with this hash on the payout's network. Check the hash. If the transaction is new, wait until it confirms. " +
			"A payment from a wallet that is not the treasury is never seen here: tell the merchant first that it was " +
			"paid, then end the payout as not paid."}
	}
	answer := PaidPayout{
		WithdrawalID: payout.ID, NetworkID: payout.BlockchainID, TxHash: paying.TxHash, Status: "confirmed",
	}
	if payout.Unclear != nil && payout.Unclear.TransactionID == paying.ID {
		answer.Status = payout.Status
		answer.DoorAnswer, err = ruleSettlement(tx, request.ConsoleDoor, person, payout, "delivered")
		return answer, err
	}
	if payout.Unclear != nil {
		return PaidPayout{}, &DoorRefusal{Code: PaidByOwnUnclear, Message: "This payout's own transaction " +
			payout.Unclear.TxHash + " landed, but the chain does not show the full amount at the destination. If it paid " +
			"this payout, paste that hash. If not, use \"It was not paid\"."}
	}
	var own, paid bool
	if err := tx.Raw(`
		SELECT EXISTS (SELECT 1 FROM signed_transaction_intents WHERE withdrawal_id = ? AND tx_hash = ?),
		       public.payout_is_paid_by(?, ?)`, payout.ID, paying.TxHash, payout.ID, paying.ID).
		Row().Scan(&own, &paid); err != nil {
		return PaidPayout{}, fmt.Errorf("read whether the transaction paid the payout: %w", err)
	}
	switch {
	case own:
		return PaidPayout{}, &DoorRefusal{Code: PaidByOwnSend, Message: "This is the payout's own transaction. " +
			"The payout ends on it by itself in a few minutes."}
	case !payout.Dead:
		return PaidPayout{}, refuseMayLand()
	case !paid:
		return PaidPayout{}, &DoorRefusal{Code: PaidByNotThis, Message: "This transaction did not pay this payout. It must " +
			"send exactly the payout's amount from the treasury to its destination, and no other payout may stand on " +
			"that transfer."}
	}

	// Shared, as the scanner's posting takes it: a Count waits, so the pin read below stays the newest.
	if err := treasurycustody.LockShared(tx, payout.BlockchainID); err != nil {
		return PaidPayout{}, err
	}
	if answer.DoorAnswer, err = recordDoorAudit(tx, request.ConsoleDoor, person, auditEntry{
		Action: paidByAuditAction, TargetType: "withdrawal", TargetID: payout.ID.String(),
		Before:   map[string]any{"status": payout.Status},
		After:    map[string]any{"status": "confirmed", "tx_hash": paying.TxHash},
		Metadata: map[string]any{"blockchain_id": payout.BlockchainID.String(), "paid_by": paying.TxHash},
	}); err != nil {
		return PaidPayout{}, err
	}
	now, err := dbclock.Wall(tx)
	if err != nil {
		return PaidPayout{}, err
	}
	if err := payout.giveUpNonce(tx, now); err != nil {
		return PaidPayout{}, err
	}
	if err := payout.confirmOn(tx, paying.ID, paying.TxHash, now); err != nil {
		return PaidPayout{}, err
	}
	if answer.PostedEffects, err = postTreasuryMovement(tx, paying.ID, person); err != nil {
		return PaidPayout{}, err
	}
	answer.ReleasedHolds, err = payout.letGo(tx, PaidPayoutCode, person, answer.AuditEventID, now)
	return answer, err
}

// Broadcast on the transaction first: the lifecycle admits no shorter path. A link to a transaction a reorg took goes.
func (payout stuckPayout) confirmOn(tx *gorm.DB, transactionID uuid.UUID, txHash string, now time.Time) error {
	if payout.Status != "broadcast" {
		if err := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'broadcast', tx_hash = ?, broadcast_at = COALESCE(broadcast_at, ?), next_attempt_at = NULL,
			       chain_transaction_id = NULL, lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       updated_at = ?
			 WHERE id = ?`, txHash, now, now, payout.ID).Error; err != nil {
			return fmt.Errorf("broadcast the payout on the transaction that paid it: %w", err)
		}
	}
	if err := outbound.LinkWithdrawalLedgerRole(tx, "paid", payout.ID, transactionID, payout.BlockchainID, now); err != nil {
		return err
	}
	if err := tx.Exec(`
		UPDATE withdrawals
		   SET status = 'confirmed', chain_transaction_id = ?, tx_hash = ?, completed_at = ?, updated_at = ?
		 WHERE id = ?`, transactionID, txHash, now, now, payout.ID).Error; err != nil {
		return fmt.Errorf("confirm the payout on the transaction that paid it: %w", err)
	}
	return nil
}

// Posts what the transaction moved at the treasury as the scanner posts it, unless the ledger counts it already:
// posted (one posting an effect, by index), or at or below a Count's pin.
func postTreasuryMovement(tx *gorm.DB, transactionID uuid.UUID, person string) (int64, error) {
	const moved = `
		  FROM chain_transactions AS paying
		  JOIN chain_events AS event ON event.chain_transaction_id = paying.id AND event.blockchain_id = paying.blockchain_id
		  JOIN chain_effects AS effect ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = effect.blockchain_id
		  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = effect.blockchain_id
		 WHERE paying.id = ? AND ` + effectAtTreasury + `
		   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
		   AND effect.wallet_id IS NULL AND effect.kind IN ('balance_delta', 'fee')`
	// A payout that never signed held nothing, so its asset may have no account yet.
	if err := tx.Exec(`
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id)
		SELECT gen_random_uuid(), moved.blockchain_id, moved.chain_asset_id
		  FROM (SELECT DISTINCT effect.blockchain_id, effect.chain_asset_id `+moved+`) AS moved
		ON CONFLICT DO NOTHING`, transactionID).Error; err != nil {
		return 0, fmt.Errorf("ensure the ledger accounts of the transaction that paid the payout: %w", err)
	}
	posted := tx.Exec(`
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
			role, source_type, chain_effect_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), account.id, moved.blockchain_id, moved.chain_asset_id,
		       CASE WHEN moved.amount < 0 THEN 'debit' ELSE 'credit' END, abs(moved.amount),
		       CASE moved.kind WHEN 'fee' THEN 'network_fee' ELSE 'chain_effect' END, 'chain_effect', moved.id, ?,
		       COALESCE(moved.event_time, clock_timestamp()), clock_timestamp()
		  FROM (SELECT effect.id, effect.blockchain_id, effect.chain_asset_id, effect.amount, effect.kind,
		               event.event_time, paying.inclusion_position, paying.created_at AS stored_at `+moved+`) AS moved
		  JOIN ledger_accounts AS account ON account.chain_asset_id = moved.chain_asset_id
		 WHERE moved.inclusion_position > `+
		sqlfrag.CountedThrough("moved.blockchain_id", "moved.chain_asset_id", "moved.inclusion_position", "moved.stored_at")+`
		ON CONFLICT DO NOTHING`, person, transactionID)
	if posted.Error != nil {
		return 0, fmt.Errorf("post what the transaction that paid the payout moved: %w", posted.Error)
	}
	return posted.RowsAffected, nil
}
