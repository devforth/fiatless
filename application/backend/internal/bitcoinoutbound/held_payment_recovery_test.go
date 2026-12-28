package bitcoinoutbound

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The backup holds a held payment whose run signed nothing; the old database sent it after. With that send still in the
// mempool nothing accepts, though the install never had a payout; once it landed the shop is told that the money left.
func TestARestoredHeldPaymentWaitsForTheSendTheOldDatabaseMade(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) { mustExec(t, tx, `DELETE FROM withdrawals`) })
	held := f.sentToTheShop(t, 21, 400_000)
	f.setAutoSweep(t, false)
	f.treasuryWalked(t)
	node := &wireNode{outcome: SendAccepted}
	lane := f.sweepWorker(t, node, &stubFees{rate: 10})
	if err := lane.OpenSweep(t.Context(), f.sweepNetwork(), f.sweepSettings()); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99`)
	restore := testutil.Dump(t, f.db)

	if err := lane.SweepNext(t.Context(), f.sweepSettings()); err != nil || len(node.wires) != 1 {
		t.Fatalf("the old database sent %d times (%v), want once", len(node.wires), err)
	}
	version := f.signed(t, &held.hold)
	f.landRun(t, version)
	f.confirmAll(t)

	restored := f.on(t, restore(t))
	restored.wantReturn(t, "premise: restored", held.hold, "sending: queued")
	restored.beginRecovery(t)
	restored.pastTheRecoveryWindow(t)
	if status := restored.recoveryStatus(t); !strings.Contains(status, held.hold.String()) {
		t.Fatalf("recovery-status does not list the held payment on its way:\n%s", status)
	}
	refused := func(what, says string) {
		t.Helper()
		var refusal *ops.RecoveryRefusal
		if err := restored.accept(t); !errors.As(err, &refusal) || refusal.Code != ops.RecoveryNotSettled ||
			!strings.Contains(refusal.Message, says) {
			t.Fatalf("accept %s = %v, want refused: %s", what, err, says)
		}
	}
	refused("before the mempool is read", "has not yet read the node's mempool")
	pending := &mempoolNode{outcome: SendAccepted, spenders: map[string]string{held.txid + ":0": version.TxID}}
	restored.cycle(t, pending)
	refused("with the old send in the mempool", version.TxID)

	testutil.Replay(t, f.db, restored.db, f.blockchainID, version.TxID)
	restored.confirmAll(t)
	restored.pastTheRecoveryWindow(t)
	pending.spenders = nil
	restored.cycle(t, pending)
	if err := restored.accept(t); err != nil {
		t.Fatal(err)
	}
	restored.wantReturn(t, "after the accept", held.hold, "waiting money_already_left: failed backup_restored")
}

// A run that signed never expires: the accept leaves it and its answer, and the lane sends the same bytes again.
func TestTheAcceptLeavesASignedReturnToItsLane(t *testing.T) {
	t.Parallel()
	for name, outcome := range map[string]SendOutcome{"sent": SendAccepted, "its answer lost": SendAmbiguous} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			held := f.sentToTheShop(t, 21, 400_000)
			f.setAutoSweep(t, false)
			f.treasuryWalked(t)
			mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99`)
			node := &wireNode{outcome: outcome}
			lane := f.returnLane(t, node, &stubFees{rate: 10})
			f.laneTurn(t, lane)
			before := f.returned(t, held.hold)
			f.beginRecovery(t)
			f.pastTheRecoveryWindow(t)
			if status := f.recoveryStatus(t); strings.Contains(status, held.hold.String()) {
				t.Fatalf("recovery-status says the accept asks again about a signed send:\n%s", status)
			}
			f.cycle(t, &mempoolNode{outcome: SendAccepted})
			if err := f.accept(t); err != nil {
				t.Fatal(err)
			}
			f.wantReturn(t, "after the accept", held.hold, before)
			node.outcome = SendAccepted
			f.timePasses(t, f.signed(t, &held.hold).RunID)
			f.laneTurn(t, lane)
			if len(node.wires) != 2 || !bytes.Equal(node.wires[0], node.wires[1]) {
				t.Fatalf("%d broadcasts, want the same bytes twice", len(node.wires))
			}
			f.wantReturn(t, "after the resend", held.hold, "sending: broadcast")
		})
	}
}

// An install whose Bitcoin lane only ever swept into its treasury waits for no reading, and its open run goes on after
// the accept.
func TestTheAcceptLeavesAConsolidationToItsLane(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) { mustExec(t, tx, `DELETE FROM withdrawals`) })
	f.customerPays(t, 21, 400_000)
	f.treasuryWalked(t)
	lane := f.returnLane(t, &wireNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := lane.OpenSweep(t.Context(), f.sweepNetwork(), f.sweepSettings()); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99`)
	f.beginRecovery(t)
	f.pastTheRecoveryWindow(t)
	if err := f.accept(t); err != nil {
		t.Fatal(err)
	}
	if got := f.scalar(t, `SELECT string_agg(status, ',') FROM bitcoin_sweep_runs`); got != "queued" {
		t.Fatalf("after the accept the consolidation is %q, want it queued", got)
	}
}

// The reading asks the node about each coin of the payments that wait or are on their way, reserved or not, page by page,
// and about no other customer's coin.
func TestTheRecoveryMempoolReadingAsksAboutHeldPayments(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.sentToTheShop(t, 21, 400_000, 100_000, 100_000)
	waits := f.customerPays(t, 22, 300_000)
	testutil.HoldPayment(t, f.db, waits.transaction, waits.wallet, f.assetID)
	f.customerPays(t, 21, 50_000)
	f.customerPays(t, 23, 700_000)
	released := f.customerPays(t, 24, 800_000)
	testutil.HoldPayment(t, f.db, released.transaction, released.wallet, f.assetID)
	mustExec(t, f.db, `UPDATE payment_holds SET status = 'released', answered_at = clock_timestamp() WHERE status = 'waiting'
		AND chain_transaction_id = ?`, released.transaction)
	f.treasuryWalked(t)
	f.setAutoSweep(t, false)
	f.laneTurn(t, f.returnLane(t, &wireNode{outcome: SendAccepted}, &stubFees{rate: 10}))
	if got := f.scalar(t, `SELECT count(*)::text FROM bitcoin_utxos WHERE status = 'reserved'`); got != "3" {
		t.Fatalf("premise: the send reserved %s coins, want its three", got)
	}
	f.beginRecovery(t)
	f.pastTheRecoveryWindow(t)
	node := &mempoolNode{outcome: SendAccepted}
	at := &MempoolPosition{page: 1}
	for call := 0; f.readings(t) == "0"; call++ {
		if call > 20 {
			t.Fatal("the reading never ended")
		}
		if _, err := f.readAsRuntime(t, node, at); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	if node.asked != 4 {
		t.Fatalf("the reading asked about %d coins, want the four of the two open held payments", node.asked)
	}
}
