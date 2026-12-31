package outbound

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const otherShopAddress = "TPyNPixJNqQ5T2wtCvT7DE4D66JUrBn2Ew"

// A customer's payment the shop sent to kindsDestination: the payment and its hold.
func (f *kindsFixture) sentAway(t *testing.T, wallet, asset uuid.UUID, amount string) (payment, hold uuid.UUID) {
	t.Helper()
	payment = testutil.SeedCustomerPayment(t, f.db, wallet, asset, amount)
	return payment, testutil.SendHeldPayment(t, f.db, payment, wallet, asset, kindsDestination)
}

func (f *kindsFixture) sendRow(t *testing.T, db *gorm.DB, hold uuid.UUID, amount string) uuid.UUID {
	t.Helper()
	return testutil.QueueSend(t, db, hold, amount, "2000000")
}

// Names the address's own debits to its wallet, as the scanner writes them.
func (f *kindsFixture) nameDebits(t *testing.T, wallet uuid.UUID) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_effects AS effect SET wallet_id = deposit.wallet_id
			FROM deposit_wallets AS deposit WHERE deposit.id = ? AND effect.address = deposit.address`, wallet)
	})
	f.latePassDone(t)
}

func (f *kindsFixture) heldPayment(t *testing.T, hold uuid.UUID) string {
	t.Helper()
	return f.text(t, `SELECT concat_ws('/', status, destination_address, usd_value, approved_by, reason,
		CASE WHEN answered_at IS NULL THEN 'unanswered' END) FROM payment_holds WHERE id = ?`, hold)
}

// The chain's time passes every signed send's expiration, deeper than the scanner rewinds: none can land any more.
func (f *kindsFixture) closeWindows(t *testing.T) {
	t.Helper()
	testutil.BuryCheckpointBlock(t, f.db, f.network, "live:tron:canonical:v1", 64)
	testutil.MustExec(t, f.db, `UPDATE chain_blocks SET block_time = now() + interval '1 hour' WHERE blockchain_id = ?`,
		f.network)
}

func (f *kindsFixture) fail(t *testing.T, id uuid.UUID, code string) {
	t.Helper()
	testutil.MustExec(t, f.db, `UPDATE withdrawals SET status = 'failed', failure_code = ?, failure_message = 'returns test',
		next_attempt_at = NULL, completed_at = clock_timestamp(), updated_at = clock_timestamp() WHERE id = ?`, code, id)
}

// A held payment the shop sent to an address leaves while its answer, its payment and its money stand and no other
// payment at the address waits. Its own hold does not stop it, and neither does a policy, Auto sweep or the treasury.
func TestAHeldPaymentsSendIsClaimedOnlyWhileItsAnswerStands(t *testing.T) {
	type scene struct {
		f                   *kindsFixture
		wallet              uuid.UUID
		address             string
		payment, hold, send uuid.UUID
	}
	waits := func(t *testing.T, s scene, asset uuid.UUID) uuid.UUID {
		payment := testutil.SeedCustomerPayment(t, s.f.db, s.wallet, asset, "5")
		testutil.HoldPayment(t, s.f.db, payment, s.wallet, asset)
		return payment
	}
	change := func(set string) func(*testing.T, scene) {
		return func(t *testing.T, s scene) {
			testutil.MustExec(t, s.f.db, `UPDATE payment_holds SET `+set+` WHERE id = ?`, s.hold)
		}
	}
	for name, test := range map[string]struct {
		settingOn bool
		// What the address saw before the payment, and what happened once its send was queued.
		before  func(*testing.T, scene)
		after   func(*testing.T, scene)
		claimed bool
	}{
		"it is alone at its address":             {claimed: true},
		"it is alone at its address, setting on": {settingOn: true, claimed: true},
		"a reorg took the payment":               {after: func(t *testing.T, s scene) { s.f.revert(t, s.payment) }},
		"the payment is confirming again": {after: func(t *testing.T, s scene) {
			testutil.WithTriggersDisabled(t, s.f.db, "chain_transactions", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE chain_transactions SET state = 'confirming', confirmed_at = NULL,
					current_confirmation_count = 1, remaining_confirmation_count = 1, progress_percent = 50 WHERE id = ?`, s.payment)
			})
		}},
		"the money left by a transaction a reorg took": {claimed: true, after: func(t *testing.T, s scene) {
			s.f.revert(t, testutil.SeedCustomerPayment(t, s.f.db, s.wallet, s.f.native, "-5"))
		}},
		"another payment of its coin waits":     {after: func(t *testing.T, s scene) { waits(t, s, s.f.native) }},
		"a payment of another coin waits":       {after: func(t *testing.T, s scene) { waits(t, s, s.f.token) }},
		"the payment confirmed again with less": {after: change(`amount = 4`)},
		"the shop is asked again":               {after: change(`status = 'waiting', destination_address = NULL`)},
		"the money left the address":            {after: func(t *testing.T, s scene) { testutil.SeedCustomerPayment(t, s.f.db, s.wallet, s.f.native, "-5") }},
		"a part of the money left the address":  {after: func(t *testing.T, s scene) { testutil.SeedCustomerPayment(t, s.f.db, s.wallet, s.f.native, "-1") }},
		"a payment at another address waits": {claimed: true, after: func(t *testing.T, s scene) {
			other, _ := s.f.depositWallet(t)
			testutil.HoldPayment(t, s.f.db, testutil.SeedCustomerPayment(t, s.f.db, other, s.f.native, "5"), other, s.f.native)
		}},
		"another payment is on its way away too":    {claimed: true, after: func(t *testing.T, s scene) { s.f.sentAway(t, s.wallet, s.f.token, "7") }},
		"the other payment that waited left itself": {claimed: true, after: func(t *testing.T, s scene) { s.f.revert(t, waits(t, s, s.f.native)) }},
		"the asset has no policy": {claimed: true, after: func(t *testing.T, s scene) {
			testutil.MustExec(t, s.f.db, `DELETE FROM chain_sweep_policies`)
		}},
		"another payment waits for a person": {after: func(t *testing.T, s scene) {
			testutil.MustExec(t, s.f.db, `UPDATE payment_holds SET status = 'needs_approval', destination_address = ?,
				answered_at = clock_timestamp() WHERE chain_transaction_id = ?`, kindsDestination, waits(t, s, s.f.native))
		}},
		"the shop named another address since": {after: func(t *testing.T, s scene) {
			change(`status = 'waiting', destination_address = NULL`)(t, s)
			change(`status = 'sending', destination_address = '`+otherShopAddress+`', answered_at = clock_timestamp()`)(t, s)
		}},
		"the payment confirmed again without this address, another paid as much": {after: func(t *testing.T, s scene) {
			testutil.MustExec(t, s.f.db, `UPDATE chain_events SET status = 'orphaned' WHERE chain_transaction_id = ?`, s.payment)
			testutil.SeedCustomerPayment(t, s.f.db, s.wallet, s.f.native, "5")
		}},
		"money left before the payment": {claimed: true, before: func(t *testing.T, s scene) {
			testutil.SeedCustomerPayment(t, s.f.db, s.wallet, s.f.native, "-3")
			s.f.confirm(t, kindsHash(999), otherShopAddress, "0", true)
		}},
		"a sweep of ours took an earlier payment's money": {claimed: true, after: func(t *testing.T, s scene) {
			testutil.SeedCustomerPayment(t, s.f.db, s.wallet, s.f.native, "2")
			s.f.fail(t, s.send, "sweep_stale")
			s.f.sweep(t, s.f.native, s.wallet, s.address, "2")
			sent := s.f.send(t, s.f.store, s.f.claim(t, true), "0.1")
			s.f.postFee(t, s.f.land(t, sent.TxHash, s.address, "0.1", true))
			if err := s.f.settle(); err != nil {
				t.Fatalf("settle the other sweep: %v", err)
			}
			s.f.nameDebits(t, s.wallet)
			s.f.sendRow(t, s.f.db, s.hold, "5")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := scene{f: newKindsFixture(t)}
			s.wallet, s.address = s.f.depositWallet(t)
			if test.before != nil {
				test.before(t, s)
			}
			s.payment, s.hold = s.f.sentAway(t, s.wallet, s.f.native, "5")
			s.send = s.f.sendRow(t, s.f.db, s.hold, "5")
			if test.after != nil {
				test.after(t, s)
			}
			if test.settingOn {
				holdPayments(t)
			}
			_, err := s.f.claimOn(s.f.store, true)
			got := s.f.text(t, `SELECT status || '/' || COALESCE(failure_code, '-') FROM withdrawals
				WHERE payment_hold_id = ? ORDER BY created_at DESC LIMIT 1`, s.hold)
			if test.claimed && (err != nil || got != "signing/-") {
				t.Fatalf("the send is %s (%v), want it claimed", got, err)
			}
			if !test.claimed && (!errors.Is(err, ErrNoWork) || got != "failed/"+SweepNotAdmittedCode) {
				t.Fatalf("the send is %s (%v), want it ended as %s", got, err, SweepNotAdmittedCode)
			}
		})
	}
}

// A token the treasury cannot send is stranded there, not at the shop's address.
func TestASendToTheShopIsClaimedPastTheTreasurysRefusal(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	_, hold := f.sentAway(t, wallet, f.token, "5")
	send := f.sendRow(t, f.db, hold, "5")
	testutil.MustExec(t, f.db, `INSERT INTO treasury_transfer_refusals (blockchain_id, chain_asset_id) VALUES (?, ?)`,
		f.network, f.token)
	other, otherAddress := f.depositWallet(t)
	f.sweep(t, f.token, other, otherAddress, "5")
	if got := f.claim(t, true).WithdrawalID; got != send {
		t.Fatalf("claimed %s, want the send %s from %s", got, send, address)
	}
	if _, err := f.claimOn(f.store, true); !errors.Is(err, ErrNoWork) {
		t.Fatalf("a sweep of the refused token: %v, want it to wait", err)
	}
}

// The signing transaction asks again: another payment held since the claim keeps the whole address.
func TestASendClaimedBeforeAnotherHoldDoesNotSign(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, _ := f.depositWallet(t)
	_, hold := f.sentAway(t, wallet, f.native, "5")
	f.sendRow(t, f.db, hold, "5")
	lease := f.claim(t, true)
	testutil.HoldPayment(t, f.db, testutil.SeedCustomerPayment(t, f.db, wallet, f.token, "5"), wallet, f.token)
	if err := f.db.Transaction(func(tx *gorm.DB) error { return admitted(tx, lease) }); !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("signing beside the hold: %v, want it not admitted", err)
	}
}

// A send ends as its rows ended and no other way: paid by one confirmed, asked again once every one failed.
func TestASendEndsOnlyAsItsRowsEnded(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	const sending = "sending/" + kindsDestination
	ends := func(t *testing.T, hold uuid.UUID, wantPaid, wantAsked string) {
		t.Helper()
		answered := testutil.AnsweredAt(t, f.db, hold)
		for what, end := range map[string]struct {
			run  func(*gorm.DB) (bool, error)
			want string
		}{
			"paid":        {func(tx *gorm.DB) (bool, error) { return false, EndReturn(tx, hold) }, wantPaid},
			"asked again": {func(tx *gorm.DB) (bool, error) { return AskAgain(tx, hold, answered, "token_refused") }, wantAsked},
			"asked again about an earlier answer": {func(tx *gorm.DB) (bool, error) {
				return AskAgain(tx, hold, answered.Add(-time.Microsecond), "token_refused")
			}, sending},
		} {
			tx := f.db.Begin()
			asked, err := end.run(tx)
			var got string
			if err == nil {
				err = tx.Raw(`SELECT concat_ws('/', status, destination_address, reason) FROM payment_holds WHERE id = ?`, hold).
					Row().Scan(&got)
			}
			tx.Rollback()
			if err != nil || got != end.want || asked != strings.HasPrefix(got, "waiting/") {
				t.Fatalf("%s: the held payment is %s (%v), want %s; it answers asked: %t", what, got, err, end.want, asked)
			}
		}
	}
	wallet, address := f.depositWallet(t)
	_, hold := f.sentAway(t, wallet, f.native, "5")
	first := f.sendRow(t, f.db, hold, "5")
	ends(t, hold, sending, sending)
	f.fail(t, first, "token_refused")
	ends(t, hold, sending, "waiting/token_refused")
	f.sendRow(t, f.db, hold, "5")
	ends(t, hold, sending, sending)

	// Its second send lands: this hold's own transaction is money that left, and is no reason to ask.
	sent := f.send(t, f.store, f.claim(t, true), "0.1")
	f.postFee(t, f.land(t, sent.TxHash, address, "0.1", true))
	f.nameDebits(t, wallet)
	ends(t, hold, sending, sending)
	if err := f.settle(); err != nil {
		t.Fatal(err)
	}
	ends(t, hold, "returned/"+kindsDestination, sending)
}

// The coin's send and a token's settle on their own transactions: paid, their fee's hold released, nothing posted beside
// what the scanner posts.
func TestASendSettlesOnItsOwnTransaction(t *testing.T) {
	t.Parallel()
	for name, asset := range map[string]func(*kindsFixture) uuid.UUID{
		"the coin": func(f *kindsFixture) uuid.UUID { return f.native },
		"a token":  func(f *kindsFixture) uuid.UUID { return f.token },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newKindsFixture(t)
			wallet, address := f.depositWallet(t)
			_, hold := f.sentAway(t, wallet, asset(f), "5")
			id := f.sendRow(t, f.db, hold, "5")
			sent := f.send(t, f.store, f.claim(t, true), "0.1")
			f.postFee(t, f.land(t, sent.TxHash, address, "0.1", true))
			if err := f.settle(); err != nil {
				t.Fatal(err)
			}
			if got := f.text(t, `
				SELECT sent.status || ' ' || (SELECT string_agg(purpose || ':' || status, ',') FROM withdrawal_reservations
				                               WHERE withdrawal_id = sent.id)
				    || ' ' || (SELECT count(*) FROM ledger_postings WHERE withdrawal_id = sent.id)
				  FROM withdrawals AS sent WHERE sent.id = ?`, id); got != "confirmed network_fee:released 0" {
				t.Fatalf("the send is %q, want it confirmed, its fee's hold released and nothing posted by it", got)
			}
		})
	}
}

// A token that takes a fee of its transfers pays the shop's address less, and the shop hears what arrived. Where nothing
// did, nothing was returned: the shop is asked again and told that the money left.
func TestASendSaysWhatReachedTheAddress(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ credited, want string }{
		"all of it": {"5", "returned 5"}, "a part": {"4.5", "returned 4.5"}, "nothing": {"0", "waiting " + ReasonMoneyLeft},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newKindsFixture(t)
			wallet, address := f.depositWallet(t)
			_, hold := f.sentAway(t, wallet, f.token, "5")
			f.sendRow(t, f.db, hold, "5")
			sent := f.send(t, f.store, f.claim(t, true), "0.1")
			transaction := f.confirm(t, sent.TxHash, address, "0.1", true)
			testutil.RecordShortPayoutTransfer(t, f.db, transaction, test.credited)
			f.postFee(t, transaction)
			f.nameDebits(t, wallet)
			if test.credited == "0" {
				f.closeWindows(t)
			}
			if err := f.settle(); err != nil {
				t.Fatal(err)
			}
			if err := EndReturn(f.db, hold); err != nil {
				t.Fatal(err)
			}
			if _, err := AskAgain(f.db, hold, testutil.AnsweredAt(t, f.db, hold), ProtocolExecutionFailed); err != nil {
				t.Fatal(err)
			}
			if got := f.text(t, `SELECT concat_ws(' ', held->>'status', held->>'amount_sent', held->>'reason')
				FROM public.held_payment(?) AS held`, hold); got != test.want {
				t.Fatalf("the shop hears %q, want %q", got, test.want)
			}
			if name != "all of it" {
				return
			}
			// A reorg takes the send: the amount stays.
			f.revert(t, transaction)
			if got := f.text(t, `SELECT public.held_payment(?)->>'amount_sent'`, hold); got != "5" {
				t.Fatalf("after a reorg took the send the shop hears %q sent, want 5", got)
			}
		})
	}
}

// A send that failed in a block can still pay in another while its window is open: it stays live, so the shop is not
// asked again and nothing more is planned for its answer. It ends failed once the window is closed.
func TestAFailedSendEndsOnlyOnceItsWindowIsClosed(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	_, hold := f.sentAway(t, wallet, f.token, "5")
	id := f.sendRow(t, f.db, hold, "5")
	sent := f.send(t, f.store, f.claim(t, true), "0.1")
	f.postFee(t, f.confirm(t, sent.TxHash, address, "0.1", false))
	state := func() string {
		t.Helper()
		if err := f.settle(); err != nil && !errors.Is(err, ErrNothingToSettle) {
			t.Fatal(err)
		}
		asked, err := AskAgain(f.db, hold, testutil.AnsweredAt(t, f.db, hold), ProtocolExecutionFailed)
		if err != nil {
			t.Fatal(err)
		}
		return f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, id) + fmt.Sprintf(", asked again: %t", asked)
	}
	if got := state(); got != "broadcast, asked again: false" {
		t.Fatalf("with its window open the failed send is %s, want it live and the shop not asked", got)
	}
	f.closeWindows(t)
	if got := state(); got != "failed, asked again: true" {
		t.Fatalf("with its window closed the failed send is %s, want it ended and the shop asked", got)
	}
}

// Its send ended as failed and lands all the same: the shop is told the money left before any other reason, its answer's
// columns are cleared and the time of the answer stays.
func TestASendThatLandedAfterItFailedSaysTheMoneyLeft(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, address := f.depositWallet(t)
	_, hold := f.sentAway(t, wallet, f.native, "5")
	id := f.sendRow(t, f.db, hold, "5")
	sent := f.send(t, f.store, f.claim(t, true), "0.1")
	f.land(t, sent.TxHash, address, "0.1", true)
	f.nameDebits(t, wallet)
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET status = 'failed', failure_code = 'expired', failure_message = 'test',
			next_attempt_at = NULL, completed_at = clock_timestamp() WHERE id = ?`, id)
	})
	if _, err := AskAgain(f.db, hold, testutil.AnsweredAt(t, f.db, hold), "expired"); err != nil {
		t.Fatal(err)
	}
	if got := f.heldPayment(t, hold); got != "waiting/"+ReasonMoneyLeft {
		t.Fatalf("the held payment is %s, want waiting for money_already_left", got)
	}
}

// The verdict of a slow pass, written while another one queues the send: the hold is locked first and its rows are read
// after, so the shop is not asked about money that is leaving.
func TestALateVerdictDoesNotAskAboutASendQueuedMeanwhile(t *testing.T) {
	t.Parallel()
	f := newKindsFixture(t)
	wallet, _ := f.depositWallet(t)
	_, hold := f.sentAway(t, wallet, f.native, "5")
	queueing := f.db.Begin()
	defer queueing.Rollback()
	testutil.MustExec(t, queueing, `SELECT 1 FROM payment_holds WHERE id = ? FOR UPDATE`, hold)
	f.sendRow(t, queueing, hold, "5")
	late, answered := make(chan error, 1), testutil.AnsweredAt(t, f.db, hold)
	go func() {
		late <- f.db.Transaction(func(tx *gorm.DB) error {
			_, err := AskAgain(tx, hold, answered, "node_refuses_the_transfer")
			return err
		})
	}()
	deadline := time.Now().Add(20 * time.Second)
	for f.count(t, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the late verdict never waited for the send")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := queueing.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-late; err != nil {
		t.Fatal(err)
	}
	if got := f.heldPayment(t, hold); got != "sending/"+kindsDestination {
		t.Fatalf("beside its queued send the held payment is %s, want sending", got)
	}
}
