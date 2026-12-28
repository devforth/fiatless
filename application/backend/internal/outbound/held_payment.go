package outbound

import (
	"sync/atomic"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
)

// HoldPayments is HOLD_PAYMENTS, set once by the composition root: a confirming payment opens a hold, and a sweep's
// claim asks whose money it takes. Everything else follows the holds themselves, so turning it off frees nothing.
//
// shortcut: one value per process, the last app.New's; pass it to each lane once a process serves two installs.
var HoldPayments atomic.Bool

// TakesNoHeldMoney is true for a sweep (aliases withdrawal and asset) that leaves held payments where they are, and
// for any other kind. A queued sweep may be older than the money it now finds, after a slow pass, a restore or a reorg:
// so it moves at most the address's confirmed money in the coin less its open holds there, and waits for an earlier
// sweep that may land again and take part of it. Asked where HOLD_PAYMENTS is on or a hold of the address is open.
// spelled writes an address as the lane's family compares it.
func TakesNoHeldMoney(spelled func(string) string) string {
	on := "FALSE"
	if HoldPayments.Load() {
		on = "TRUE"
	}
	holds := sqlfrag.OpenHolds("withdrawal.source_wallet_id")
	return `(withdrawal.kind <> 'sweep'
	    OR NOT (` + on + ` OR EXISTS (SELECT 1 FROM ` + holds + `))
	    OR withdrawal.amount <= (
	           SELECT money.confirmed - COALESCE((
	                  SELECT sum(held.amount) FROM ` + holds + ` AND held.chain_asset_id = withdrawal.chain_asset_id), 0)
	             FROM (SELECT deposit.id AS deposit_wallet_id, deposit.wallet_id, deposit.address
	                     FROM deposit_wallets AS deposit WHERE deposit.id = withdrawal.source_wallet_id OFFSET 0) AS swept
	            CROSS JOIN LATERAL (` + sqlfrag.ConfirmedMoney("swept", "withdrawal.chain_asset_id", "asset.standard = 'native'",
		"9223372036854775807", spelled) + `) AS money)
	       AND NOT EXISTS (
	           SELECT 1 FROM (SELECT * FROM withdrawals WHERE source_wallet_id = withdrawal.source_wallet_id
	                             AND kind = 'sweep' AND status IN ('confirmed', 'failed') OFFSET 0) AS earlier
	            CROSS JOIN LATERAL (SELECT state FROM chain_transactions
	                                 WHERE id = earlier.chain_transaction_id OFFSET 0) AS settled_on
	            WHERE settled_on.state <> 'confirmed'
	              AND (settled_on.state <> 'reverted' OR ` + MayLandAgain("earlier") + `)))`
}

func asWritten(address string) string { return address }
