package bitcoinoutbound

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

type customerPayment struct {
	transaction, wallet, hold uuid.UUID
	txid, address             string
}

// A confirmed payment of these outputs to the customer address of the key, its coins read by the ingester.
func (f *outboundFixture) customerPays(t *testing.T, keySeed byte, outputs ...int64) customerPayment {
	t.Helper()
	key := testKey(keySeed)
	address, script := taprootAddress(t, key)
	if f.depositKeys[address] == nil {
		if f.depositKeys == nil {
			f.depositKeys = map[string]*btcec.PrivateKey{}
		}
		f.depositKeys[address] = key
		f.registerDepositWallet(t, address)
	}
	total := int64(0)
	for _, sats := range outputs {
		total += sats
	}
	paid := customerPayment{address: address, wallet: uuid.MustParse(f.scalar(t, `
		SELECT id::text FROM deposit_wallets WHERE blockchain_id = ? AND address = ?`, f.blockchainID, address))}
	paid.transaction = testutil.SeedCustomerPayment(t, f.db, paid.wallet, f.assetID, btcText(total))
	paid.txid = f.scalar(t, `SELECT tx_hash FROM chain_transactions WHERE id = ?`, paid.transaction)
	for vout, sats := range outputs {
		mustExec(t, f.db, `
			INSERT INTO bitcoin_utxos (id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			       observed_block_id, observed_position, chain_transaction_id, status)
			SELECT gen_random_uuid(), blockchain_id, tx_hash, ?, ?, ?, ?, inclusion_block_id, inclusion_position, id, 'available'
			  FROM chain_transactions WHERE id = ?`, vout, address, script, sats, paid.transaction)
	}
	mustExec(t, f.db, `
		INSERT INTO bitcoin_utxo_ingestion_cursors (blockchain_id, next_position, replay_position)
		SELECT blockchain_id, inclusion_position + 1, inclusion_position + 1 FROM chain_transactions WHERE id = ?
		ON CONFLICT (blockchain_id) DO UPDATE SET next_position = EXCLUDED.next_position,
		       replay_position = EXCLUDED.replay_position`, paid.transaction)
	return paid
}

func shopAddress(t *testing.T) string {
	t.Helper()
	address, _ := taprootAddress(t, testKey(99))
	return address
}

// The same payment held and sent to the shop's address.
func (f *outboundFixture) sentToTheShop(t *testing.T, keySeed byte, outputs ...int64) customerPayment {
	t.Helper()
	paid := f.customerPays(t, keySeed, outputs...)
	paid.hold = testutil.SendHeldPayment(t, f.db, paid.transaction, paid.wallet, f.assetID, shopAddress(t))
	return paid
}

func (f *outboundFixture) answerAgain(t *testing.T, hold uuid.UUID, address string) {
	t.Helper()
	mustExec(t, f.db, `UPDATE payment_holds SET status = 'sending', destination_address = ?, reason = NULL,
		answered_at = clock_timestamp() WHERE id = ?`, address, hold)
}

// The consolidation lane as fiatless_runtime.
func (f *outboundFixture) returnLane(t *testing.T, node Node, fees FeeSource) *Worker {
	t.Helper()
	store, err := NewStore(f.runtimePool(t))
	if err != nil {
		t.Fatal(err)
	}
	return f.sweepWorkerOn(t, store, node, fees)
}

// Each of the lane's four tasks once.
func (f *outboundFixture) laneTurn(t *testing.T, worker *Worker) {
	t.Helper()
	ctx, settings := context.Background(), f.sweepSettings()
	for _, err := range []error{
		worker.OpenSweep(ctx, f.sweepNetwork(), settings), worker.SweepNext(ctx, settings),
		worker.LinkSweeps(ctx, settings), worker.SettleSweeps(ctx, settings),
	} {
		if err != nil && !errors.Is(err, ErrSweepNotSent) {
			t.Fatal(err)
		}
	}
}

// The hold and its reason, then its runs in turn.
func (f *outboundFixture) returned(t *testing.T, hold uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT hold.status || COALESCE(' ' || hold.reason, '') || ': ' || COALESCE((
		           SELECT string_agg(run.status || COALESCE(' ' || run.failure_code, ''), ', ' ORDER BY run.created_at)
		             FROM bitcoin_sweep_runs AS run WHERE run.payment_hold_id = hold.id), 'no run')
		  FROM payment_holds AS hold WHERE hold.id = ?`, hold)
}

func (f *outboundFixture) wantReturn(t *testing.T, what string, hold uuid.UUID, want string) {
	t.Helper()
	if got := f.returned(t, hold); got != want {
		t.Fatalf("%s: the held payment is %q, want %q", what, got, want)
	}
}

type signedRun struct {
	TxID    string    `gorm:"column:txid"`
	RunID   uuid.UUID `gorm:"column:run_id"`
	Paid    int64     `gorm:"column:treasury_sat"`
	Address string    `gorm:"column:treasury_address"`
}

// The newest version of the held payment's newest run, or of the newest ordinary one.
func (f *outboundFixture) signed(t *testing.T, hold *uuid.UUID) signedRun {
	t.Helper()
	var version signedRun
	if err := f.db.Raw(`
		SELECT version.txid, version.run_id, version.treasury_sat, run.treasury_address
		  FROM bitcoin_sweep_intents AS version JOIN bitcoin_sweep_runs AS run ON run.id = version.run_id
		 WHERE run.payment_hold_id IS NOT DISTINCT FROM ? ORDER BY version.created_at DESC LIMIT 1`, hold).
		Scan(&version).Error; err != nil || version.TxID == "" {
		t.Fatalf("the run signed nothing (%v)", err)
	}
	return version
}

// The coins a run's reservation took, as txid:vout, sorted.
func (f *outboundFixture) coinsOf(t *testing.T, run uuid.UUID) []consolidationCoin {
	t.Helper()
	var coins []consolidationCoin
	rows, err := f.db.Raw(`
		SELECT coin.txid || ':' || coin.vout, coin.address, coin.amount_sat
		  FROM bitcoin_sweep_runs AS run
		  JOIN bitcoin_utxos AS coin ON run.reservation_id IN (coin.reserved_by_reservation_id, coin.spent_by_reservation_id)
		 WHERE run.id = ? ORDER BY 1`, run).Rows()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var coin consolidationCoin
		if err := rows.Scan(&coin.outpoint, &coin.address, &coin.sats); err != nil {
			t.Fatal(err)
		}
		coins = append(coins, coin)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return coins
}

func outpoints(coins []consolidationCoin) string {
	names := make([]string, 0, len(coins))
	for _, coin := range coins {
		names = append(names, coin.outpoint)
	}
	return strings.Join(names, " ")
}

// The version in a block, as the scanner stores it, not confirmed yet.
func (f *outboundFixture) landRun(t *testing.T, version signedRun) uuid.UUID {
	t.Helper()
	landed := f.landSpend(t, version.TxID, f.coinsOf(t, version.RunID),
		[]treasuryOutput{{address: version.Address, sats: version.Paid}})
	mustExec(t, f.db, `
		UPDATE chain_effects AS effect SET wallet_id = wallet.id
		  FROM chain_events AS event, wallets AS wallet
		 WHERE event.id = effect.event_id AND event.chain_transaction_id = ? AND wallet.address = effect.address
		   AND wallet.address <> ?`, landed, f.treasury)
	return landed
}

func (f *outboundFixture) confirmAll(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100, observed_position = 99`)
	f.drainAsRuntime(t, f.runtimePool(t))
}

// A held payment sent to the shop's address goes there with exactly its own coins, while the network's consolidation
// goes beside it; the ledger loses what the address did, whichever step links the transfer.
func TestAHeldBitcoinPaymentGoesToTheShopsAddress(t *testing.T) {
	t.Parallel()
	for _, linkedByTheLane := range []bool{false, true} {
		t.Run(map[bool]string{false: "linked as it confirms", true: "linked by the lane"}[linkedByTheLane], func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			sent := f.sentToTheShop(t, 21, 400_000, 100_000)
			beside := f.customerPays(t, 21, 300_000)
			other := f.customerPays(t, 22, 600_000)
			node := &wireNode{outcome: SendAccepted}
			lane := f.returnLane(t, node, &stubFees{rate: 10})
			for range 2 {
				f.laneTurn(t, lane)
			}
			f.wantReturn(t, "after its send", sent.hold, "sending: broadcast")
			version, ordinary := f.signed(t, &sent.hold), f.signed(t, nil)
			if got, want := outpoints(f.coinsOf(t, version.RunID)), sent.txid+":0 "+sent.txid+":1"; got != want {
				t.Fatalf("the send spends %s, want the payment's own coins %s", got, want)
			}
			if got, want := outpoints(f.coinsOf(t, ordinary.RunID)), other.txid+":0"; got != want {
				t.Fatalf("the consolidation beside it spends %s, want %s alone", got, want)
			}
			if version.Address != shopAddress(t) || ordinary.Address != f.treasury || len(node.wires) != 2 {
				t.Fatalf("the send pays %s, the consolidation %s, over %d broadcasts", version.Address, ordinary.Address,
					len(node.wires))
			}

			for _, run := range []signedRun{version, ordinary} {
				f.landRun(t, run)
				if linkedByTheLane {
					if err := lane.LinkSweeps(t.Context(), f.sweepSettings()); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.confirmAll(t)
			for range 3 {
				f.laneTurn(t, lane)
			}
			f.wantReturn(t, "after it landed", sent.hold, "returned: confirmed")
			if got := f.postedFor(t, version.TxID); got != "-500000 sat (1 debits, 0 credits)" &&
				got != "-500000 sat (2 debits, 0 credits)" {
				t.Fatalf("the ledger posted %s for the send, want the coins' 500,000 sat out and nothing in", got)
			}
			if got := f.postedFor(t, ordinary.TxID); !strings.HasSuffix(got, "(1 debits, 1 credits)") {
				t.Fatalf("the ledger posted %s for the consolidation, want both its legs", got)
			}
			if got, want := f.scalar(t, `
				SELECT (object->>'amount_sent') || ' ' || (object->>'tx_hash') || ' ' || (object->>'status')
				  FROM (SELECT held_payment(?) AS object) AS held`, sent.hold),
				btcText(version.Paid)+" "+version.TxID+" returned"; got != want {
				t.Fatalf("the shop reads %q, want %q", got, want)
			}

			// The address is free again: what else came to it is swept.
			f.laneTurn(t, lane)
			if got, want := outpoints(f.coinsOf(t, f.signed(t, nil).RunID)), beside.txid+":0"; got != want {
				t.Fatalf("the next consolidation spends %s, want the coin beside the payment %s", got, want)
			}
		})
	}
}

func (f *outboundFixture) spendElsewhere(t *testing.T, txid string, vout int) {
	t.Helper()
	mustExec(t, f.db, `UPDATE bitcoin_utxos SET status = 'spent', spent_by_txid = ?, spent_at = clock_timestamp(),
		updated_at = clock_timestamp() WHERE txid = ? AND vout = ?`, strings.Repeat("5e", 32), txid, vout)
}

// Of a payment's coins those still there go; with none left nothing is signed and the shop is asked again.
func TestAReturnTakesTheCoinsStillThere(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	one, both := f.sentToTheShop(t, 21, 400_000, 100_000), f.sentToTheShop(t, 22, 400_000, 100_000)
	f.customerPays(t, 22, 700_000)
	// The first transaction paid another customer too.
	mustExec(t, f.db, `
		INSERT INTO bitcoin_utxos (id, blockchain_id, txid, vout, address, script_pubkey, amount_sat, observed_block_id,
		       observed_position, chain_transaction_id, status)
		SELECT gen_random_uuid(), coin.blockchain_id, coin.txid, 2, other.address, other.script_pubkey, 300000,
		       coin.observed_block_id, coin.observed_position, coin.chain_transaction_id, 'available'
		  FROM bitcoin_utxos AS coin, (SELECT * FROM bitcoin_utxos WHERE txid = ? LIMIT 1) AS other
		 WHERE coin.txid = ? AND coin.vout = 1`, both.txid, one.txid)
	f.setAutoSweep(t, false)
	f.spendElsewhere(t, one.txid, 0)
	f.spendElsewhere(t, both.txid, 0)
	f.spendElsewhere(t, both.txid, 1)
	node := &wireNode{outcome: SendAccepted}
	lane := f.returnLane(t, node, &stubFees{rate: 10})
	for range 3 {
		f.laneTurn(t, lane)
	}
	f.wantReturn(t, "one coin left", one.hold, "sending: broadcast")
	if got, want := outpoints(f.coinsOf(t, f.signed(t, &one.hold).RunID)), one.txid+":1"; got != want {
		t.Fatalf("the send spends %s, want the coin left %s", got, want)
	}
	f.wantReturn(t, "no coin left", both.hold, "waiting coins_not_available: failed coins_not_available")
	if len(node.wires) != 1 {
		t.Fatalf("%d broadcasts, want the one with a coin", len(node.wires))
	}
}

// A coin another transaction holds is waited for: read as gone, it would send the shop a false answer.
func TestAReturnWaitsForACoinAnotherTransactionHolds(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	sent := f.sentToTheShop(t, 21, 400_000)
	f.setAutoSweep(t, false)
	lane := f.sweepWorker(t, &wireNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := lane.OpenSweep(t.Context(), f.sweepNetwork(), f.sweepSettings()); err != nil {
		t.Fatal(err)
	}
	other := f.db.Begin()
	defer other.Rollback()
	mustExec(t, other, `SELECT 1 FROM bitcoin_utxos WHERE txid = ? FOR UPDATE`, sent.txid)
	done := make(chan error, 1)
	go func() { done <- lane.SweepNext(context.Background(), f.sweepSettings()) }()
	testutil.WaitForLockWait(t, f.db, "coin.script_pubkey, coin.amount_sat")
	if err := other.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.wantReturn(t, "once the coin is free", sent.hold, "sending: broadcast")
}

// The network's consolidation still passes by a coin another transaction holds, and settles only once its credit in the
// treasury is linked: a return has none.
func TestAConsolidationKeepsItsOwnRulesBesideReturns(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	taken, free := f.customerPays(t, 22, 300_000), f.customerPays(t, 23, 600_000)
	lane := f.sweepWorker(t, &wireNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := lane.OpenSweep(t.Context(), f.sweepNetwork(), f.sweepSettings()); err != nil {
		t.Fatal(err)
	}
	other := f.db.Begin()
	defer other.Rollback()
	mustExec(t, other, `SELECT 1 FROM bitcoin_utxos WHERE txid = ? FOR UPDATE`, taken.txid)
	soon, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := lane.SweepNext(soon, f.sweepSettings()); err != nil {
		t.Fatalf("the consolidation beside a coin another transaction holds: %v", err)
	}
	other.Rollback()
	version := f.signed(t, nil)
	if got := outpoints(f.coinsOf(t, version.RunID)); got != free.txid+":0" {
		t.Fatalf("the consolidation spends %s, want the free coin %s:0", got, free.txid)
	}

	f.landRun(t, version)
	f.confirmAll(t)
	settled := func(want string) {
		t.Helper()
		if err := lane.SettleSweeps(t.Context(), f.sweepSettings()); err != nil {
			t.Fatal(err)
		}
		if got := f.scalar(t, `SELECT status FROM bitcoin_sweep_runs WHERE id = ?`, version.RunID); got != want {
			t.Fatalf("the consolidation is %q, want %q", got, want)
		}
	}
	credit := func(linked bool) {
		testutil.WithTriggersDisabled(t, f.db, "bitcoin_sweep_transaction_links", func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE bitcoin_sweep_transaction_links SET is_treasury = ? WHERE address = ?`, linked, f.treasury)
		})
	}
	credit(false)
	settled("broadcast")
	credit(true)
	settled("confirmed")
}

func (f *outboundFixture) confirmations(t *testing.T, paid customerPayment, count int) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE chain_transactions SET state = CASE ?::int WHEN 1 THEN 'confirmed' ELSE 'detected' END,
			current_confirmation_count = ?, remaining_confirmation_count = 1 - ?, progress_percent = 100 * ?,
			confirmed_at = CASE WHEN ?::int = 1 THEN now() END WHERE id = ?`, count, count, count, count, count,
			paid.transaction)
	})
}

// A fee source that changes something once, between a run's claim and its signature.
type changingFees struct{ change func() }

func (s *changingFees) FeeRate(context.Context) (int64, error) {
	if change := s.change; change != nil {
		s.change = nil
		change()
	}
	return 10, nil
}

// What keeps a held payment from leaving: its run is not claimed and lets the consolidation beside it go, and one
// claimed just before is not signed either, at no attempt. Once it is gone the payment goes.
func TestAReturnLeavesOnlyAsItsAnswerStands(t *testing.T) {
	t.Parallel()
	holds := func(t *testing.T, f *outboundFixture, sql string, args ...any) {
		testutil.WithTriggersDisabled(t, f.db, "payment_holds", func(tx *gorm.DB) { mustExec(t, tx, sql, args...) })
	}
	for name, change := range map[string]func(t *testing.T, f *outboundFixture, sent customerPayment) (undo func()){
		"the run pays another address": func(t *testing.T, f *outboundFixture, sent customerPayment) func() {
			elsewhere, _ := taprootAddress(t, testKey(98))
			readdress := func(address string) {
				mustExec(t, f.db, `UPDATE bitcoin_sweep_runs SET treasury_address = ? WHERE payment_hold_id = ?`, address, sent.hold)
			}
			readdress(elsewhere)
			return func() { readdress(shopAddress(t)) }
		},
		"the answer is gone": func(t *testing.T, f *outboundFixture, sent customerPayment) func() {
			holds(t, f, `UPDATE payment_holds SET status = 'waiting', destination_address = NULL WHERE id = ?`, sent.hold)
			return func() {
				holds(t, f, `UPDATE payment_holds SET status = 'sending', destination_address = ? WHERE id = ?`, shopAddress(t), sent.hold)
			}
		},
		"the payment confirms again": func(t *testing.T, f *outboundFixture, sent customerPayment) func() {
			f.confirmations(t, sent, 0)
			return func() { f.confirmations(t, sent, 1) }
		},
		"another payment at the address waits": func(t *testing.T, f *outboundFixture, sent customerPayment) func() {
			later := f.customerPays(t, 21, 50_000)
			testutil.HoldPayment(t, f.db, later.transaction, later.wallet, f.assetID)
			return func() {
				mustExec(t, f.db, `UPDATE payment_holds SET status = 'released', answered_at = clock_timestamp()
					WHERE chain_transaction_id = ?`, later.transaction)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			sent := f.sentToTheShop(t, 21, 400_000)
			f.customerPays(t, 22, 600_000)
			node := &wireNode{outcome: SendAccepted}
			var undo func()
			lane := f.returnLane(t, node, &changingFees{change: func() { undo = change(t, f, sent) }})
			if err := lane.OpenSweep(t.Context(), f.sweepNetwork(), f.sweepSettings()); err != nil {
				t.Fatal(err)
			}
			if err := lane.SweepNext(t.Context(), f.sweepSettings()); err != nil || undo == nil {
				t.Fatalf("the change after the claim: %v", err)
			}
			if got := f.scalar(t, `SELECT concat_ws(' ', status, attempt_count) FROM bitcoin_sweep_runs
				WHERE payment_hold_id = ?`, sent.hold); got != "queued 0" || len(node.wires) != 0 {
				t.Fatalf("a run claimed before the change is %q after %d broadcasts, want it back unsigned", got, len(node.wires))
			}
			mustExec(t, f.db, `UPDATE bitcoin_sweep_runs SET next_attempt_at = clock_timestamp()`)
			for range 2 {
				if err := lane.SweepNext(t.Context(), f.sweepSettings()); err != nil {
					t.Fatal(err)
				}
			}
			if got := f.scalar(t, `SELECT string_agg(concat_ws(' ', status, attempt_count, payment_hold_id IS NOT NULL), ', '
				ORDER BY created_at, payment_hold_id) FROM bitcoin_sweep_runs`); len(node.wires) != 1 ||
				!strings.Contains(got, "queued 0 t") || !strings.Contains(got, "broadcast 1 f") {
				t.Fatalf("after %d broadcasts the runs are %q, want the held payment's queued and the other sent", len(node.wires), got)
			}
			undo()
			if err := lane.SweepNext(t.Context(), f.sweepSettings()); err != nil || len(node.wires) != 2 {
				t.Fatalf("once nothing keeps it: %v after %d broadcasts, want it sent", err, len(node.wires))
			}
		})
	}
}

// A held payment too small for its fee is never signed, whatever the consolidations' minimum; its shop hears so once.
func TestAReturnTooSmallForItsFeeAsksTheShop(t *testing.T) {
	t.Parallel()
	for name, sent := range map[string]struct {
		sats, rate int64
		goes       bool
	}{
		"less than its fee":            {sats: 10_000, rate: 100},
		"most of it would be the fee":  {sats: 21_000, rate: 100},
		"the rest would be dust":       {sats: 400, rate: 1},
		"under the sweep minimum goes": {sats: 5_000, rate: 10, goes: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			held := f.sentToTheShop(t, 21, sent.sats)
			told := f.scalar(t, heldPaymentEvents, held.hold)
			node := &wireNode{outcome: SendAccepted}
			lane := f.returnLane(t, node, &stubFees{rate: sent.rate})
			for range 3 {
				f.laneTurn(t, lane)
			}
			if sent.goes {
				f.wantReturn(t, name, held.hold, "sending: broadcast")
				return
			}
			f.wantReturn(t, name, held.hold, "waiting "+outbound.ReasonAmountBelowFee+": failed "+outbound.ReasonAmountBelowFee)
			if len(node.wires) != 0 || f.scalar(t, `SELECT count(*)::text FROM bitcoin_utxos WHERE status = 'available'`) != "1" {
				t.Fatalf("%d broadcasts, want nothing signed and the coin free", len(node.wires))
			}
			if got, want := f.scalar(t, heldPaymentEvents, held.hold), told+" waiting:"+outbound.ReasonAmountBelowFee; got != want {
				t.Fatalf("the shop heard %q, want %q", got, want)
			}
		})
	}
}

const heldPaymentEvents = `
	SELECT string_agg((payload->>'status') || ':' || COALESCE(payload->>'reason', ''), ' ' ORDER BY created_at)
	  FROM outbox_events WHERE event_type = 'held_payment.updated' AND payload->>'held_payment_id' = ?::text`

// A return the node refused at its floor is made dearer below the consolidations' minimum, over the same coins, and
// lands; while its answer may not go the signed bytes go out again as they are.
func TestAReturnUnderTheSweepMinimumIsMadeDearer(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	held := f.sentToTheShop(t, 21, 50_000)
	f.setAutoSweep(t, false)
	node := &wireNode{outcome: SendRejected, err: errors.New("-26: min relay fee not met")}
	fees := &stubFees{rate: 10}
	lane := f.returnLane(t, node, fees)
	settings := SweepSettings{MinimumSweepSat: 100_000}
	send := func(want int) {
		t.Helper()
		if err := lane.SweepNext(t.Context(), settings); err != nil && !errors.Is(err, ErrSweepNotSent) {
			t.Fatal(err)
		}
		if len(node.wires) != want {
			t.Fatalf("%d broadcasts, want %d", len(node.wires), want)
		}
		f.timePasses(t, f.signed(t, &held.hold).RunID)
	}
	if err := lane.OpenSweep(t.Context(), f.sweepNetwork(), settings); err != nil {
		t.Fatal(err)
	}
	send(1)
	first := f.signed(t, &held.hold)

	later := f.customerPays(t, 21, 60_000)
	testutil.HoldPayment(t, f.db, later.transaction, later.wallet, f.assetID)
	fees.rate = 20
	send(2)
	if !bytes.Equal(node.wires[0], node.wires[1]) {
		t.Fatal("while another payment at the address waits the return was signed again")
	}
	mustExec(t, f.db, `UPDATE payment_holds SET status = 'released', answered_at = clock_timestamp()
		WHERE chain_transaction_id = ?`, later.transaction)
	node.outcome, node.err = SendAccepted, nil
	send(3)
	dearer := f.signed(t, &held.hold)
	if dearer.TxID == first.TxID || dearer.Paid >= first.Paid || dearer.Address != shopAddress(t) ||
		outpoints(f.coinsOf(t, dearer.RunID)) != held.txid+":0" {
		t.Fatalf("the dearer version is %+v after %+v, want less over the same coin to the same address", dearer, first)
	}
	dearerLanded := f.landRun(t, dearer)
	f.confirmAll(t)
	for range 2 {
		f.laneTurn(t, lane)
	}
	f.wantReturn(t, "after the dearer version landed", held.hold, "returned: confirmed")

	// The shop is shown the version on the chain, or the newest that was.
	shown := func(when string, want signedRun) {
		t.Helper()
		if got := f.scalar(t, `SELECT concat_ws(' ', sent->>'tx_hash', sent->>'amount_sent')
			FROM held_payment(?) AS sent`, held.hold); got != want.TxID+" "+btcText(want.Paid) {
			t.Fatalf("%s the shop is shown %s, want %s of %d sat", when, got, want.TxID, want.Paid)
		}
	}
	shown("after the dearer version landed", dearer)
	if err := f.rewind(t, dearerLanded); err != nil {
		t.Fatal(err)
	}
	firstLanded := f.landRun(t, first)
	f.confirmAll(t)
	shown("with the first version in its place", first)
	if err := f.rewind(t, firstLanded); err != nil {
		t.Fatal(err)
	}
	shown("with neither on the chain", dearer)
}

// Neither the network's switch nor its interval nor a history still owed keeps a return, and one does not count as the
// network's last consolidation.
func TestAReturnAsksNeitherAutoSweepNorTheInterval(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	held := f.sentToTheShop(t, 21, 400_000)
	other := f.customerPays(t, 22, 600_000)
	mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'pending', history_sync_completed_at = NULL
		WHERE id = ?`, held.wallet)
	f.setAutoSweep(t, false)
	mustExec(t, f.db, `UPDATE chain_sweep_switches SET interval_minutes = 1440`)
	lane := f.returnLane(t, &wireNode{outcome: SendAccepted}, &stubFees{rate: 10})
	f.laneTurn(t, lane)
	f.wantReturn(t, "with auto sweep off", held.hold, "sending: broadcast")
	if got := f.runsInFlight(t); got != "1" {
		t.Fatalf("%s runs with auto sweep off, want the return alone", got)
	}
	f.setAutoSweep(t, true)
	f.laneTurn(t, lane)
	if got, want := outpoints(f.coinsOf(t, f.signed(t, nil).RunID)), other.txid+":0"; got != want {
		t.Fatalf("the consolidation spends %s, want %s: a return does not start the interval", got, want)
	}
}

// A return out of attempts that signed nothing ends with auto sweep off, and its shop is asked again.
func TestAReturnOutOfAttemptsAsksTheShopWithAutoSweepOff(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	held := f.sentToTheShop(t, 21, 400_000)
	f.setAutoSweep(t, false)
	lane := f.returnLane(t, &wireNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := lane.OpenSweep(t.Context(), f.sweepNetwork(), f.sweepSettings()); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `UPDATE bitcoin_sweep_runs SET attempt_count = max_attempts`)
	for range 2 {
		f.laneTurn(t, lane)
	}
	f.wantReturn(t, "out of attempts", held.hold, "waiting attempts_exhausted: failed attempts_exhausted")

	// The next answer gets a run of its own; the failed one belongs to the answer before it.
	f.answerAgain(t, held.hold, shopAddress(t))
	for range 2 {
		f.laneTurn(t, lane)
	}
	f.wantReturn(t, "answered again", held.hold, "sending: failed attempts_exhausted, broadcast")
}

// No run opens before the ingester read the payment's block, nor while the payment confirms again: its coins would read
// as gone. None opens beside another payment that waits; during a recovery none opens and none is followed.
func TestAReturnOpensOnlyWhereItsCoinsAreKnown(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	held := f.sentToTheShop(t, 21, 400_000)
	f.setAutoSweep(t, false)
	lane := f.returnLane(t, &wireNode{outcome: SendAccepted}, &stubFees{rate: 10})
	cursor := func(next, replay int64) {
		mustExec(t, f.db, `UPDATE bitcoin_utxo_ingestion_cursors SET next_position = ?, replay_position = ?`, next, replay)
	}
	for _, behind := range [][2]int64{{5, 5}, {9, 5}} {
		cursor(behind[0], behind[1])
		f.laneTurn(t, lane)
		f.wantReturn(t, fmt.Sprintf("the ingester at %v", behind), held.hold, "sending: no run")
	}
	cursor(6, 6)
	f.confirmations(t, held, 0)
	f.laneTurn(t, lane)
	f.wantReturn(t, "while the payment confirms again", held.hold, "sending: no run")
	f.confirmations(t, held, 1)
	later := f.customerPays(t, 21, 50_000)
	testutil.HoldPayment(t, f.db, later.transaction, later.wallet, f.assetID)
	f.laneTurn(t, lane)
	f.wantReturn(t, "beside another that waits", held.hold, "sending: no run")
	mustExec(t, f.db, `UPDATE payment_holds SET status = 'released', answered_at = clock_timestamp()
		WHERE chain_transaction_id = ?`, later.transaction)
	testutil.OpenRecoveryHold(t, f.db)
	f.laneTurn(t, lane)
	f.wantReturn(t, "during a recovery", held.hold, "sending: no run")
	testutil.WithTriggersDisabled(t, f.db, "recovery_holds", func(tx *gorm.DB) { mustExec(t, tx, `DELETE FROM recovery_holds`) })
	f.laneTurn(t, lane)
	f.wantReturn(t, "after it", held.hold, "sending: broadcast")
	mustExec(t, f.db, `UPDATE bitcoin_sweep_runs SET status = 'failed', failure_code = 'every_send_refused',
		next_attempt_at = NULL, updated_at = clock_timestamp()`)
	// Another replica may see the failure before the shop is asked: this answer had its run.
	if err := openReturns(f.db, f.blockchainID, "test"); err != nil {
		t.Fatal(err)
	}
	f.wantReturn(t, "failed, not asked yet", held.hold, "sending: failed every_send_refused")
	testutil.OpenRecoveryHold(t, f.db)
	f.laneTurn(t, lane)
	f.wantReturn(t, "failed during a recovery", held.hold, "sending: failed every_send_refused")
}

// The version a run gave up on lands after the shop named another address: the money went once, and the shop hears that
// it left instead of a second send.
func TestAGivenUpReturnThatLandsLateIsNotPaidTwice(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	held := f.sentToTheShop(t, 21, 400_000)
	f.setAutoSweep(t, false)
	refusing := f.returnLane(t, floorRefusal(), &stubFees{rate: 10})
	for turn := 0; !strings.HasPrefix(f.returned(t, held.hold), "waiting"); turn++ {
		if turn > 40 {
			t.Fatalf("after %d turns the held payment is %q, want its shop asked again", turn, f.returned(t, held.hold))
		}
		f.laneTurn(t, refusing)
		if runs := f.scalar(t, `SELECT COALESCE(max(id::text), '') FROM bitcoin_sweep_runs`); runs != "" {
			f.timePasses(t, uuid.MustParse(runs))
		}
	}
	f.wantReturn(t, "every send refused", held.hold, "waiting "+sweepEverySendRefused+": failed "+sweepEverySendRefused)
	version := f.signed(t, &held.hold)

	other, _ := taprootAddress(t, testKey(97))
	f.answerAgain(t, held.hold, other)
	landed := f.landSpend(t, version.TxID, []consolidationCoin{{outpoint: held.txid + ":0", address: held.address, sats: 400_000}},
		[]treasuryOutput{{address: version.Address, sats: version.Paid}})
	mustExec(t, f.db, `UPDATE chain_effects SET wallet_id = (SELECT id FROM wallets WHERE address = ?)
		WHERE address = ? AND event_id IN (SELECT id FROM chain_events WHERE chain_transaction_id = ?)`,
		held.address, held.address, landed)
	f.confirmAll(t)
	node := &wireNode{outcome: SendAccepted}
	lane := f.returnLane(t, node, &stubFees{rate: 10})
	for range 3 {
		f.laneTurn(t, lane)
	}
	f.wantReturn(t, "after the first version landed", held.hold,
		"waiting "+outbound.ReasonMoneyLeft+": failed "+sweepEverySendRefused+", failed "+heldCoinsNotAvailable)
	if len(node.wires) != 0 {
		t.Fatalf("%d broadcasts to the second address, want none", len(node.wires))
	}
	if got := f.postedFor(t, version.TxID); got != "-400000 sat (1 debits, 0 credits)" {
		t.Fatalf("the ledger posted %s for the late send, want the coin's 400,000 sat out", got)
	}
}

// A paid return a reorg took off the chain goes out again byte for byte, and its shop's answer stands.
func TestAReturnAReorgTookIsSentAgain(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	held := f.sentToTheShop(t, 21, 400_000)
	f.setAutoSweep(t, false)
	node := &wireNode{outcome: SendAccepted}
	lane := f.returnLane(t, node, &stubFees{rate: 10})
	f.laneTurn(t, lane)
	landed := f.landRun(t, f.signed(t, &held.hold))
	f.confirmAll(t)
	for range 2 {
		f.laneTurn(t, lane)
	}
	f.wantReturn(t, "after it landed", held.hold, "returned: confirmed")
	if err := f.rewind(t, landed); err != nil {
		t.Fatal(err)
	}
	f.laneTurn(t, lane)
	if len(node.wires) != 2 || !slices.Equal(node.wires[0], node.wires[1]) {
		t.Fatalf("%d broadcasts, want the same bytes twice", len(node.wires))
	}
	f.wantReturn(t, "after the reorg", held.hold, "returned: confirmed")
}

// A consolidation of the address's earlier coins may land after the payment: it took none of the payment's money, and the
// shop hears the send's own reason.
func TestAnEarlierConsolidationIsNotTheMoneyLeft(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.customerPays(t, 21, 300_000)
	fees := &stubFees{rate: 10}
	lane := f.returnLane(t, &wireNode{outcome: SendAccepted}, fees)
	f.laneTurn(t, lane)
	held := f.sentToTheShop(t, 21, 10_000)
	f.landRun(t, f.signed(t, nil))
	f.confirmAll(t)
	fees.rate = 100
	for range 3 {
		f.laneTurn(t, lane)
	}
	f.wantReturn(t, "too small for its fee", held.hold,
		"waiting "+outbound.ReasonAmountBelowFee+": failed "+outbound.ReasonAmountBelowFee)
}

// The shop heard of the failed run and named another address while a second process read the same run: its late verdict
// leaves the new answer, and the log does not say otherwise. Not parallel: it takes the process's log.
func TestALateReadingOfAFailedReturnLeavesANewerAnswer(t *testing.T) {
	logs := captureLogs(t)
	f := newOutboundFixture(t)
	held := f.sentToTheShop(t, 21, 400_000)
	if err := openReturns(f.db, f.blockchainID, "test"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `UPDATE bitcoin_sweep_runs SET status = 'failed', failure_code = 'every_send_refused',
		next_attempt_at = NULL, updated_at = clock_timestamp()`)
	other, _ := taprootAddress(t, testKey(98))
	testutil.AnswerAnewDuring(t, f.db, held.hold, other, func() error { return followReturns(f.db, f.blockchainID) })
	f.wantReturn(t, "after the late verdict", held.hold, "sending: failed every_send_refused")
	if strings.Contains(logs.String(), "waits for a new answer") {
		t.Fatalf("the log says that the payment on its way waits:\n%s", logs)
	}
}

// A return whose run cannot open keeps no consolidation waiting.
func TestAFailingReturnStopsNoConsolidation(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.sentToTheShop(t, 21, 400_000)
	f.customerPays(t, 22, 600_000)
	mustExec(t, f.db, `ALTER TABLE bitcoin_sweep_runs ADD CONSTRAINT broken CHECK (payment_hold_id IS NULL)`)
	lane := f.returnLane(t, &wireNode{outcome: SendAccepted}, &stubFees{rate: 10})
	testutil.RequireRefusal(t, lane.OpenSweep(t.Context(), f.sweepNetwork(), f.sweepSettings()), "23514", "broken",
		"the held payment's run")
	if got := f.scalar(t, `SELECT count(*)::text FROM bitcoin_sweep_runs WHERE status = 'queued'`); got != "1" {
		t.Fatalf("%s consolidations opened beside the failing return, want one", got)
	}
}

// The database keeps one run a held payment while none failed, beside the network's one consolidation in flight.
func TestAHeldPaymentHasOneRunAtATime(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	first, second := f.sentToTheShop(t, 21, 400_000), f.sentToTheShop(t, 22, 400_000)
	open := func(hold any) error {
		return f.db.Exec(`INSERT INTO bitcoin_sweep_runs (id, blockchain_id, chain_asset_id, treasury_address, next_attempt_at,
			created_by, payment_hold_id) VALUES (gen_random_uuid(), ?, ?, ?, now(), 'test', ?)`, f.blockchainID, f.assetID,
			shopAddress(t), hold).Error
	}
	for _, hold := range []any{first.hold, second.hold, nil} {
		if err := open(hold); err != nil {
			t.Fatal(err)
		}
	}
	testutil.RequireRefusal(t, open(nil), "23505", "uq_bitcoin_sweep_runs_in_flight", "a second consolidation")
	testutil.RequireRefusal(t, open(first.hold), "23505", "uq_bitcoin_sweep_runs_live_return", "a second run of one payment")
	for name, end := range map[string]func() error{
		"told as paid": func() error { return outbound.EndReturn(f.db, first.hold) },
		"asked again": func() error {
			_, err := outbound.AskAgain(f.db, first.hold, testutil.AnsweredAt(t, f.db, first.hold), "early")
			return err
		},
	} {
		if err := end(); err != nil {
			t.Fatal(err)
		}
		f.wantReturn(t, name+" beside its live run", first.hold, "sending: queued")
	}
	settle := func(status, code string) {
		mustExec(t, f.db, `UPDATE bitcoin_sweep_runs SET status = ?, failure_code = NULLIF(?, ''), next_attempt_at = NULL
			WHERE payment_hold_id = ?`, status, code, first.hold)
	}
	settle("failed", "coins_not_available")
	if err := open(first.hold); err != nil {
		t.Fatalf("a run after the failed one: %v", err)
	}
	testutil.RequireRefusal(t, open(uuid.New()), "23503", "fk_bitcoin_sweep_runs_payment_hold", "a run of no held payment")
}

// What the console and the backlog say of the network's consolidations counts no return; the address's other coins age
// from the end of the return, which held them.
func TestAReturnIsNoConsolidation(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	held := f.sentToTheShop(t, 21, 400_000)
	// Another coin came to the address three days ago.
	f.agedCoins(t, held.address, 1, 300_000, 72*time.Hour, 72*time.Hour)
	lane := f.returnLane(t, &wireNode{outcome: SendAccepted}, &stubFees{rate: 10})
	f.setAutoSweep(t, false)
	f.laneTurn(t, lane)
	if owed := f.runbookBacklog(t); len(owed) != 0 {
		t.Fatalf("the runbook lists %v at an address a return holds, want nothing", owed)
	}
	reads := func() string {
		t.Helper()
		open, err := ops.OpenConsolidations(t.Context(), f.db, f.blockchainID)
		if err != nil {
			t.Fatal(err)
		}
		state, err := ops.ReadSweepState(t.Context(), f.db, f.blockchainID)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%d open, swept: %t", len(open), state.LastSweepAt != nil)
	}
	if got := reads(); got != "0 open, swept: false" {
		t.Fatalf("with a return on its way the console reads %s, want none open", got)
	}
	f.landRun(t, f.signed(t, &held.hold))
	f.confirmAll(t)
	for range 2 {
		f.laneTurn(t, lane)
	}
	f.wantReturn(t, "after it landed", held.hold, "returned: confirmed")
	if got := reads(); got != "0 open, swept: false" {
		t.Fatalf("after the return the console reads %s, want no sweep yet", got)
	}

	// The lane never opened a consolidation, then one with room for the coin beside the payment.
	f.requireBacklog(t, 0)
	if owed := f.runbookBacklog(t); len(owed) != 1 {
		t.Fatalf("after the return the runbook lists %v, want the coin beside the payment", owed)
	}
	f.customerPays(t, 22, 600_000)
	history := func(status string) {
		mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = ?, history_sync_completed_at =
			CASE WHEN ? = 'completed' THEN now() END WHERE id = ?`, status, status, held.wallet)
	}
	history("pending")
	f.setAutoSweep(t, true)
	f.laneTurn(t, lane)
	aged := func(table, set string, args ...any) {
		testutil.WithTriggersDisabled(t, f.db, table, func(tx *gorm.DB) { mustExec(t, tx, `UPDATE `+table+` SET `+set, args...) })
	}
	aged("payment_holds", `answered_at = now() - interval '9 hours'`)
	aged("bitcoin_sweep_runs", `updated_at = now() - interval '5 hours' WHERE payment_hold_id IS NOT NULL`)
	aged("bitcoin_sweep_runs", `created_at = now() - interval '7 hours' WHERE payment_hold_id IS NULL`)
	f.requireBacklog(t, 5*time.Hour)
	aged("bitcoin_sweep_runs", `created_at = now() - interval '4 hours' WHERE payment_hold_id IS NULL`)
	f.requireBacklog(t, 0)
	// A return that ran since vouches for nothing.
	aged("bitcoin_sweep_runs", `created_at = now() - interval '7 hours' WHERE payment_hold_id IS NULL`)
	aged("bitcoin_sweep_runs", `created_at = now() - interval '1 hour' WHERE payment_hold_id IS NOT NULL`)
	f.requireBacklog(t, 5*time.Hour)
}

// The follow, the open and the claim run every cycle: on statistics from before the payments sent away, or on none, each
// reads the ones on their way and none of those that arrived.
func TestTheReturnsStepsLeaveThePaidOnesAlone(t *testing.T) {
	t.Parallel()
	const paid = 500
	f := newOutboundFixture(t)
	done := f.sentToTheShop(t, 21, 400_000)
	f.setAutoSweep(t, false)
	lane := f.sweepWorker(t, &wireNode{outcome: SendAccepted}, &stubFees{rate: 10})
	f.laneTurn(t, lane)
	f.landRun(t, f.signed(t, &done.hold))
	f.confirmAll(t)
	for range 2 {
		f.laneTurn(t, lane)
	}
	f.wantReturn(t, "premise", done.hold, "returned: confirmed")
	mustExec(t, f.db, `ANALYZE`)
	for _, copied := range []struct{ table, key, own string }{
		{"chain_transactions", "id = (SELECT chain_transaction_id FROM payment_holds)", `'id', md5('t' || i)::uuid,
			'tx_hash', encode(sha256(convert_to('copy-' || i, 'UTF8')), 'hex')`},
		{"payment_holds", "status = 'returned'", `'id', md5('h' || i)::uuid, 'chain_transaction_id', md5('t' || i)::uuid`},
		{"bitcoin_utxo_reservations", "id = (SELECT reservation_id FROM bitcoin_sweep_runs)",
			`'id', md5('r' || i)::uuid, 'reservation_token', md5('k' || i)::uuid`},
		{"bitcoin_sweep_runs", "status = 'confirmed'", `'id', md5('n' || i)::uuid, 'reservation_id', md5('r' || i)::uuid,
			'payment_hold_id', md5('h' || i)::uuid`},
	} {
		columns := f.scalar(t, `SELECT string_agg(attname, ', ') FROM pg_attribute
			WHERE attrelid = ?::regclass AND attnum > 0 AND NOT attisdropped AND attgenerated = ''`, copied.table)
		testutil.WithTriggersDisabled(t, f.db, copied.table, func(tx *gorm.DB) {
			mustExec(t, tx, `
				INSERT INTO `+copied.table+` (`+columns+`)
				SELECT `+columns+` FROM (
				    SELECT (jsonb_populate_record(one, jsonb_build_object(`+copied.own+`))).*
				      FROM `+copied.table+` AS one, generate_series(1, ?) AS i WHERE one.`+copied.key+`) AS copy`, paid)
		})
	}
	goes := f.sentToTheShop(t, 22, 400_000)
	tables := []string{"payment_holds", "bitcoin_sweep_runs", "chain_transactions"}
	for _, statistics := range []string{"from before", "none"} {
		if statistics == "none" {
			mustExec(t, f.db, `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
				WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'i')`)
		}
		tx := f.db.Begin()
		store, err := NewStore(tx)
		if err != nil {
			t.Fatal(err)
		}
		step := func(name string, run func() error) {
			t.Helper()
			before := testutil.RowsRead(t, tx, tables...)
			if err := run(); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			read := testutil.RowsRead(t, tx, tables...) - before
			t.Logf("statistics %s: %s read %d rows", statistics, name, read)
			if read > 120 {
				t.Errorf("statistics %s: %s read %d rows beside %d payments sent away", statistics, name, read, paid)
			}
		}
		step("the open", func() error { return openReturns(tx, f.blockchainID, "test") })
		step("the follow", func() error { return followReturns(tx, f.blockchainID) })
		step("the claim", func() error {
			run, err := store.ClaimSweep(t.Context(), "test", []uuid.UUID{f.blockchainID}, sweepLeaseDuration)
			if err == nil && *run.PaymentHoldID != goes.hold {
				t.Errorf("the claim took the run of %s, want %s", run.PaymentHoldID, goes.hold)
			}
			return err
		})
		if err := tx.Rollback().Error; err != nil {
			t.Fatal(err)
		}
	}
}
