package outbound

import (
	"fmt"
	"sync/atomic"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// HoldPayments is HOLD_PAYMENTS, set once by the composition root: a confirming payment opens a hold, and a sweep's
// claim asks whose money it takes. Everything else follows the holds themselves, so turning it off frees nothing.
//
// shortcut: one value per process, the last app.New's; pass it to each lane once a process serves two installs.
var HoldPayments atomic.Bool

// TakesNoHeldMoney is true for a sweep (aliases withdrawal and asset) that leaves held payments where they are, and
// for any other kind. A queued sweep may be older than the money it now finds, after a slow pass, a restore or a reorg:
// so it moves at most the address's confirmed money in the coin less its open holds there, and waits for an earlier
// sweep that may land again and take part of it. Asked where HOLD_PAYMENTS is on or a hold of the address is open. A
// held payment on its way to the shop's address asks for itself alone (sqlfrag.ReturnMayGo). spelled writes an address
// as the lane's family compares it.
func TakesNoHeldMoney(spelled func(string) string) string {
	on := "FALSE"
	if HoldPayments.Load() {
		on = "TRUE"
	}
	holds := sqlfrag.OpenHolds("withdrawal.source_wallet_id")
	return `(withdrawal.kind <> 'sweep'
	    OR CASE WHEN withdrawal.payment_hold_id IS NOT NULL THEN ` + sqlfrag.ReturnMayGo("withdrawal") + `
	    ELSE NOT (` + on + ` OR EXISTS (SELECT 1 FROM ` + holds + `))
	    OR withdrawal.amount <= (
	           SELECT money.confirmed - COALESCE((
	                  SELECT sum(held.amount) FROM ` + holds + ` AND held.chain_asset_id = withdrawal.chain_asset_id), 0)
	             FROM (SELECT deposit.id AS deposit_wallet_id, deposit.wallet_id, deposit.address
	                     FROM deposit_wallets AS deposit WHERE deposit.id = withdrawal.source_wallet_id OFFSET 0) AS swept
	            CROSS JOIN LATERAL (` + sqlfrag.ConfirmedMoney("swept", "withdrawal.chain_asset_id", "asset.standard = 'native'",
		sqlfrag.AnyPosition, spelled) + `) AS money)
	       AND NOT EXISTS (
	           SELECT 1 FROM (SELECT * FROM withdrawals WHERE source_wallet_id = withdrawal.source_wallet_id
	                             AND kind = 'sweep' AND status IN ('confirmed', 'failed') OFFSET 0) AS earlier
	            CROSS JOIN LATERAL (SELECT state FROM chain_transactions
	                                 WHERE id = earlier.chain_transaction_id OFFSET 0) AS settled_on
	            WHERE settled_on.state <> 'confirmed'
	              AND (settled_on.state <> 'reverted' OR ` + MayLandAgain("earlier") + `)) END)`
}

// AsWritten spells an address of a family that has one spelling.
func AsWritten(address string) string { return address }

// Why a held payment the shop sent to an address waits for its answer again, where the send says none of its own.
const (
	ReasonMoneyLeft      = "money_already_left"
	ReasonBroughtLess    = "payment_brought_less"
	ReasonAmountBelowFee = "amount_below_fee"
	// A backup was restored: the lost database may have sent it.
	ReasonRestored = "restored"
)

// EndReturn ends a held payment's send as paid, once one of its sends is confirmed. The hold is locked first, so the
// sends are read as they are after every writer before this one.
func EndReturn(tx *gorm.DB, hold uuid.UUID) error {
	if err := lockHold(tx, hold); err != nil {
		return err
	}
	if err := tx.Exec(`
		UPDATE payment_holds AS hold SET status = 'returned'
		 WHERE hold.id = ? AND hold.status = 'sending'
		   AND (EXISTS (SELECT 1 FROM withdrawals AS sent WHERE sent.payment_hold_id = hold.id AND sent.status = 'confirmed')
		        OR EXISTS (SELECT 1 FROM bitcoin_sweep_runs AS run WHERE run.payment_hold_id = hold.id AND run.status = 'confirmed'))`,
		hold).Error; err != nil {
		return fmt.Errorf("end a held payment's send: %w", err)
	}
	return nil
}

// AskAgain makes a held payment whose every send failed wait for a new answer, saying why, and answers whether it did:
// one that arrived since stays. answered is the time of the answer the reason belongs to: one given since stays too. The
// answer's own columns go, but for its time.
func AskAgain(tx *gorm.DB, hold uuid.UUID, answered time.Time, reason string) (bool, error) {
	if err := lockHold(tx, hold); err != nil {
		return false, err
	}
	asked := tx.Exec(`
		UPDATE payment_holds AS hold
		   SET status = 'waiting', destination_address = NULL, destination_tag = NULL, usd_value = NULL,
		       new_destination = FALSE, approved_by = NULL,
		       reason = CASE WHEN `+sqlfrag.MoneyLeft("hold")+` THEN '`+ReasonMoneyLeft+`' ELSE ? END,
		       restored = restored OR ? = '`+ReasonRestored+`'
		 WHERE hold.id = ? AND hold.status = 'sending' AND hold.answered_at = ?
		   AND NOT EXISTS (SELECT 1 FROM withdrawals AS sent WHERE sent.payment_hold_id = hold.id AND sent.status <> 'failed')
		   AND NOT EXISTS (SELECT 1 FROM bitcoin_sweep_runs AS run WHERE run.payment_hold_id = hold.id AND run.status <> 'failed')`,
		reason, reason, hold, answered)
	if asked.Error != nil {
		return false, fmt.Errorf("ask again about a held payment: %w", asked.Error)
	}
	return asked.RowsAffected == 1, nil
}

func lockHold(tx *gorm.DB, hold uuid.UUID) error {
	if err := tx.Exec(`SELECT 1 FROM payment_holds WHERE id = ? FOR UPDATE`, hold).Error; err != nil {
		return fmt.Errorf("lock a held payment: %w", err)
	}
	return nil
}
