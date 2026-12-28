package tronoutbound

import (
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A sweep of 5 was queued for one payment; a reorg took that payment and the next 5 at the address wait for the shop.
// The sweep ends unsigned. With the payment released the same sweep is sent.
func TestAQueuedTronSweepLeavesTheNextPaymentThatIsHeld(t *testing.T) {
	t.Parallel()
	for name, released := range map[string]bool{"held": false, "released": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSweepFixture(t)
			wallet, deposit := f.depositWallet(t, 1)
			token := f.sweepableToken(t).assetID
			lost := testutil.SeedCustomerPayment(t, f.db, wallet, token, "5")
			sweep := f.sweep(t, f.db, sweepRow{asset: token, wallet: wallet, address: deposit, amount: "5",
				maxFee: tokenSweepCapSun})
			mustExec(t, f.db, `UPDATE chain_events SET status = 'orphaned', finality = 'provisional'
				WHERE chain_transaction_id = ?`, lost)
			mustExec(t, f.db, `UPDATE chain_transactions SET state = 'reverted', inclusion_block_id = NULL,
				inclusion_position = NULL, inclusion_block_hash = NULL, current_confirmation_count = 0,
				remaining_confirmation_count = required_confirmation_count, progress_percent = 0, scanner_stale = true,
				reverted_at = now() WHERE id = ?`, lost)
			testutil.HoldPayment(t, f.db, testutil.SeedCustomerPayment(t, f.db, wallet, token, "5"), wallet, token)
			if released {
				mustExec(t, f.db, `UPDATE payment_holds SET status = 'released', answered_at = clock_timestamp()`)
			}
			node := &sweepNode{trx: map[string]int64{deposit: tokenSweepCapSun}, tokens: map[string]int64{deposit: 5_000_000}}
			f.sweepCycle(t, node)
			state := f.text(t, sweepState, sweep)
			if released && node.sends != 1 || !released && (node.sends != 0 ||
				!strings.Contains(state, outbound.SweepNotAdmittedCode)) {
				t.Fatalf("the sweep is %s, sent %d times", state, node.sends)
			}
		})
	}
}
