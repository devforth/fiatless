package confirmationworker

import (
	"context"
	"errors"
	"math/big"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// HOLD_PAYMENTS for one test, which runs alone: the setting is the process's.
func holdPayments(t *testing.T) {
	t.Helper()
	outbound.HoldPayments.Store(true)
	t.Cleanup(func() { outbound.HoldPayments.Store(false) })
}

type paymentHold struct {
	ID       string `gorm:"column:id"`
	WalletID string `gorm:"column:deposit_wallet_id"`
	AssetID  string `gorm:"column:chain_asset_id"`
	Amount   string `gorm:"column:amount"`
	Status   string `gorm:"column:status"`
}

func holdsOf(t *testing.T, db *gorm.DB, payment uuid.UUID) []paymentHold {
	t.Helper()
	var holds []paymentHold
	if err := db.Raw(`SELECT id, deposit_wallet_id, chain_asset_id, trim_scale(amount)::text AS amount, status
		FROM payment_holds WHERE chain_transaction_id = ? ORDER BY deposit_wallet_id, chain_asset_id`, payment).
		Scan(&holds).Error; err != nil {
		t.Fatal(err)
	}
	return holds
}

// The credits each transaction.confirmed of the payment named, oldest first, exactly as sent.
func confirmedCredits(t *testing.T, db *gorm.DB, payment uuid.UUID) []string {
	t.Helper()
	var credits []string
	if err := db.Raw(`SELECT (payload->'credits')::text FROM outbox_events
		WHERE aggregate_id = ? AND event_type = 'transaction.confirmed' ORDER BY occurred_at, id`, payment.String()).
		Scan(&credits).Error; err != nil {
		t.Fatal(err)
	}
	return credits
}

// A credit as transaction.confirmed spells it; hold is the hold's id, or empty for a credit that names none.
func creditText(wallet uuid.UUID, asset uuid.UUID, amount, hold string) string {
	if hold != "" {
		hold = `, "held_payment_id": "` + hold + `"`
	}
	customer := map[string]string{"00000000-0000-4000-8000-00000000000a": "customer-a1",
		"00000000-0000-4000-8000-00000000000b": "customer-b2"}[wallet.String()]
	return `{"asset": "%", "amount": "` + amount + `", "asset_id": "` + asset.String() + `", "wallet_id": "` +
		wallet.String() + `", "external_id": "` + customer + `"` + hold + `}`
}

// One payment to two customers: each credit gets one hold, in the transaction that confirms the payment, and the event
// names it. With the setting off there is no hold and the event is what it always was.
func TestAConfirmationHoldsEachCreditItNames(t *testing.T) {
	pay := func(t *testing.T) (evmArrivals, uuid.UUID, []paymentHold, []string) {
		f := seedEVMArrivalsOn(t, "11155111")
		paid := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
			erc20TransferLog(5, f.contract, f.stranger, f.customerA, 6_000_000),
			erc20TransferLog(6, f.contract, f.stranger, f.customerB, 7_000_000)}, nil))
		return f, paid, holdsOf(t, f.db, paid), confirmedCredits(t, f.db, paid)
	}
	told := func(t *testing.T, f evmArrivals, holdA, holdB string) string {
		t.Helper()
		var code string
		if err := f.db.Raw(`SELECT coin.code FROM chain_assets AS asset JOIN coins AS coin ON coin.id = asset.coin_id
			WHERE asset.id = ?`, f.token).Row().Scan(&code); err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll("["+creditText(f.depositA, f.token, "6", holdA)+", "+
			creditText(f.depositB, f.token, "7", holdB)+"]", "%", code)
	}
	t.Run("off", func(t *testing.T) {
		f, _, holds, credits := pay(t)
		if len(holds) != 0 || !reflect.DeepEqual(credits, []string{told(t, f, "", "")}) {
			t.Fatalf("with the setting off: holds %+v, credits %v", holds, credits)
		}
	})
	t.Run("on", func(t *testing.T) {
		holdPayments(t)
		f, paid, holds, credits := pay(t)
		if len(holds) != 2 || holds[0].Amount != "6" || holds[1].Amount != "7" ||
			holds[0].WalletID != f.depositA.String() || holds[0].Status != "waiting" || holds[1].Status != "waiting" {
			t.Fatalf("holds = %+v, want customer A's 6 and customer B's 7, waiting", holds)
		}
		if want := []string{told(t, f, holds[0].ID, holds[1].ID)}; !reflect.DeepEqual(credits, want) {
			t.Fatalf("transaction.confirmed credits = %v\nwant %v", credits, want)
		}
		var together bool
		if err := f.db.Raw(`SELECT bool_and(hold.xmin = event.xmin) FROM payment_holds AS hold, outbox_events AS event
			WHERE hold.chain_transaction_id = ? AND event.aggregate_id = ?`, paid, paid.String()).
			Row().Scan(&together); err != nil || !together {
			t.Fatalf("the holds and the event committed together: %t (%v)", together, err)
		}
		// Nothing changed, so nothing is said or asked again.
		f.drain(t, f.block(t, 100))
		if again := confirmedCredits(t, f.db, paid); len(again) != 1 || !reflect.DeepEqual(holdsOf(t, f.db, paid), holds) {
			t.Fatalf("a second drain: credits %v, holds %+v", again, holdsOf(t, f.db, paid))
		}
	})
}

// The shop reads its held payments in getTransaction and listTransactions and releases one, with the setting off by
// then too. The same answer again changes nothing, and nobody answers for a payment that is not held. The audit log
// names the key that released it and where from, once.
func TestAShopReleasesAHeldPaymentOnce(t *testing.T) {
	holdPayments(t)
	f := seedEVMArrivalsOn(t, "11155111")
	paid := f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(5, f.contract, f.stranger, f.customerA, 6_000_000),
		erc20TransferLog(6, f.contract, f.stranger, f.customerB, 7_000_000)}, nil))
	outbound.HoldPayments.Store(false)
	holds := holdsOf(t, f.db, paid)
	if len(holds) != 2 {
		t.Fatalf("holds = %+v, want two", holds)
	}
	store, err := repositories.NewSQLExternalAPIStore(runtimeConnection(t, f.db), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	shown := func(a, b string) {
		t.Helper()
		one, err := store.GetTransaction(t.Context(), paid)
		if err != nil {
			t.Fatal(err)
		}
		listed, err := store.ListTransactions(t.Context(), repositories.TransactionListQuery{Limit: 10})
		if err != nil || len(listed) != 1 {
			t.Fatalf("listTransactions: %d rows (%v)", len(listed), err)
		}
		for call, credits := range map[string][]repositories.ExternalTransactionCreditRecord{
			"getTransaction": one.Credits, "listTransactions": listed[0].Credits} {
			if len(credits) != 2 || credits[0].HeldPayment == nil || credits[1].HeldPayment == nil ||
				credits[0].HeldPayment.ID.String() != holds[0].ID || credits[0].HeldPayment.Status != a ||
				credits[1].HeldPayment.ID.String() != holds[1].ID || credits[1].HeldPayment.Status != b {
				t.Fatalf("%s names %+v, want the holds %s and %s", call, credits, a, b)
			}
		}
	}
	answeredAt := func() (at string) {
		t.Helper()
		if err := f.db.Raw(`SELECT answered_at::text FROM payment_holds WHERE id = ?`, holds[0].ID).
			Row().Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	shown("waiting", "waiting")
	var first string
	for round := range 2 {
		held, err := store.AnswerHeldPayment(reqctx.WithClient(t.Context(), "203.0.113.7:4000", "shop/1"),
			uuid.MustParse(holds[0].ID), nil, "shop", nil)
		if err != nil || held.Status != "released" || held.ID.String() != holds[0].ID {
			t.Fatalf("release %d answered %+v (%v)", round+1, held, err)
		}
		if round == 0 {
			first = answeredAt()
		}
	}
	if again := answeredAt(); again != first {
		t.Fatalf("the second release moved answered_at from %s to %s", first, again)
	}
	shown("released", "waiting")
	if _, err := store.AnswerHeldPayment(t.Context(), uuid.New(), nil, "shop", nil); !errors.Is(err, repositories.ErrExternalAPINotFound) {
		t.Fatalf("releasing an unknown id: %v, want not found", err)
	}
	var audited []string
	if err := f.db.Raw(`SELECT concat_ws(' ', actor_id, target_type, target_id, host(source_ip), before_state->>'status',
		after_state->>'status') FROM audit_events WHERE action = 'held_payment.release'`).Scan(&audited).Error; err != nil {
		t.Fatal(err)
	}
	if want := "operator:shop held_payment " + holds[0].ID + " 203.0.113.7 waiting released"; len(audited) != 1 ||
		audited[0] != want {
		t.Fatalf("the audit log holds %q, want %q alone", audited, want)
	}
}

// A reorg took the payment: a release would have the shop credit money that is gone, so it is refused and nothing
// changes, until the payment confirms again. An answer given before the reorg stands. The operator's runbook lists the
// payment while the shop owes an answer for it.
func TestAHeldPaymentOffTheChainIsNotReleased(t *testing.T) {
	holdPayments(t)
	n := seedDetectedNetwork(t, detectedFamilies(t)[0], 3)
	hash := "0x" + strings.Repeat("d5", 32)
	payment := n.pay(t, hash, 100)
	n.check(t, 102)
	holds := holdsOf(t, n.db, payment)
	if len(holds) != 1 {
		t.Fatalf("premise: holds = %+v, want one", holds)
	}
	store, err := repositories.NewSQLExternalAPIStore(runtimeConnection(t, n.db), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	runbook, err := os.ReadFile("../../../frontend/docs-site/operate/alerts/payouts.md")
	if err != nil {
		t.Fatal(err)
	}
	_, query, _ := strings.Cut(string(runbook), "-- The payments that wait for the merchant's answer\n")
	query, _, _ = strings.Cut(query, "```")
	listed := func(when string, want bool) {
		t.Helper()
		var rows []struct{ ID, AssetKey, Amount string }
		if err := n.db.Raw(query).Scan(&rows).Error; err != nil {
			t.Fatalf("the runbook's query: %v", err)
		}
		if got := len(rows) == 1 && rows[0].ID == holds[0].ID && rows[0].Amount == holds[0].Amount; got != want ||
			len(rows) > 1 {
			t.Fatalf("the runbook lists %+v %s, want the payment %t", rows, when, want)
		}
	}
	listed("while it waits", true)
	refused := func(when string) {
		t.Helper()
		_, err := store.AnswerHeldPayment(t.Context(), uuid.MustParse(holds[0].ID), nil, "shop", nil)
		var conflict *repositories.ConflictError
		if !errors.As(err, &conflict) || conflict.Code != "payment_not_confirmed" {
			t.Fatalf("a release %s = %v, want payment_not_confirmed", when, err)
		}
		if now := holdsOf(t, n.db, payment); now[0] != holds[0] {
			t.Fatalf("a release %s left the hold %+v, want %+v", when, now[0], holds[0])
		}
	}
	revertThroughTheScanner(t, lateLinkFixture{db: n.db, transactionID: payment})
	mustExec(t, n.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE id = ?`, n.blocks[100])
	refused("of a reverted payment")
	listed("while it is off the chain", false)
	n.pay(t, hash, 103)
	n.check(t, 103)
	refused("of a payment that confirms again")
	n.check(t, 105)
	if credits := confirmedCredits(t, n.db, payment); len(credits) != 2 || !strings.Contains(credits[1], holds[0].ID) {
		t.Fatalf("the confirmations told %v, want the second to name the hold again", credits)
	}
	release := func(when string) {
		t.Helper()
		if held, err := store.AnswerHeldPayment(t.Context(), uuid.MustParse(holds[0].ID), nil, "shop", nil); err != nil ||
			held.Status != "released" {
			t.Fatalf("a release %s answered %+v (%v)", when, held, err)
		}
	}
	release("once it confirmed again")
	listed("after its release", false)
	revertThroughTheScanner(t, lateLinkFixture{db: n.db, transactionID: payment})
	release("repeated after another reorg")
}

// Confirmed, reorganised out and confirmed again with another amount: one hold with one id. While it waits its amount
// follows the payment; once released it stays released, and the event still names it.
func TestAHeldPaymentThatConfirmsAgainKeepsItsHold(t *testing.T) {
	holdPayments(t)
	f := seedEVMCustomers(t)
	var paid uuid.UUID
	land := func(position int64, atomic int64) canonical.Transaction {
		contract := f.contract
		return f.observedAt(t, position, "0x"+strings.Repeat("a1", 31)+"0"+string(rune('0'+position-100)),
			chainevm.Observation{TxHash: "0x" + strings.Repeat("da", 32), From: f.stranger, To: &contract,
				ValueAtomic: "0", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
				Logs: []chainevm.LogObservation{erc20TransferLog(3, f.contract, f.stranger, f.customerA, atomic)}})
	}
	var first paymentHold
	for round, step := range []struct {
		atomic       int64
		amount       string
		status       string
		releaseAfter bool
	}{
		{10_000_000, "10", "waiting", false},
		{25_000_000, "25", "waiting", true},
		{40_000_000, "25", "released", false},
	} {
		transaction := land(int64(100+round), step.atomic)
		if round > 0 {
			f.reorg(t, paid, "0x"+strings.Repeat("a1", 31)+"0"+string(rune('0'+round-1)))
		}
		paid = writeAsScanner(t, f.db, f.blockchainID, transaction, f.addressMode())
		confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, paid, transaction.Block)
		holds := holdsOf(t, f.db, paid)
		if round == 0 && len(holds) == 1 {
			first = holds[0]
		}
		if len(holds) != 1 || holds[0].ID != first.ID || holds[0].Amount != step.amount || holds[0].Status != step.status {
			t.Fatalf("confirmation %d left the holds %+v, want %s's %s, %s", round+1, holds, first.ID, step.amount, step.status)
		}
		if credits := confirmedCredits(t, f.db, paid); len(credits) != round+1 ||
			!strings.Contains(credits[round], `"held_payment_id": "`+first.ID+`"`) {
			t.Fatalf("confirmation %d told %v, want the same hold named", round+1, credits)
		}
		if step.releaseAfter {
			mustExec(t, f.db, `UPDATE payment_holds SET status = 'released', answered_at = clock_timestamp()`)
		}
	}
}

// Held, off the chain and seen again: transaction.detected names no hold, since nothing is to be answered before the
// payment confirms; the confirmation names it again.
func TestAHeldPaymentSeenAgainIsDetectedWithoutItsHold(t *testing.T) {
	holdPayments(t)
	n := seedDetectedNetwork(t, detectedFamilies(t)[0], 3)
	hash := "0x" + strings.Repeat("d4", 32)
	payment := n.pay(t, hash, 100)
	n.check(t, 102)
	if holds := holdsOf(t, n.db, payment); len(holds) != 1 {
		t.Fatalf("premise: holds = %+v, want one", holds)
	}
	revertThroughTheScanner(t, lateLinkFixture{db: n.db, transactionID: payment})
	mustExec(t, n.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE id = ?`, n.blocks[100])
	n.pay(t, hash, 103)
	n.check(t, 103)
	n.check(t, 105)
	var named []string
	if err := n.db.Raw(`SELECT event_type || ' ' || (payload::text LIKE '%held_payment_id%') FROM outbox_events
		WHERE aggregate_id = ? ORDER BY occurred_at, id`, payment.String()).Scan(&named).Error; err != nil {
		t.Fatal(err)
	}
	if want := []string{"transaction.confirmed true", "transaction.reverted true", "transaction.detected false",
		"transaction.confirmed true"}; !slices.Equal(named, want) {
		t.Fatalf("the events and whether each names the hold: %v, want %v", named, want)
	}
}

// A payment the shop was told of before the setting was on is not told again and is never held, whatever late work it
// gets. A coin of it nobody was told of yet is held.
func TestLateWorkOnAPaymentAlreadyToldHoldsOnlyWhatWasNeverTold(t *testing.T) {
	f := seedEVMArrivalsOn(t, "11155111")
	f.admit(t, f.second)
	payment := f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(5, f.contract, f.stranger, f.customerA, 6_000_000),
		erc20TransferLog(6, f.secondContract, f.stranger, f.customerA, 7_000_000)}, nil)
	paid := f.confirmPayment(t, payment)
	holdPayments(t)
	mustExec(t, f.db, `INSERT INTO late_work_transactions (chain_transaction_id, blockchain_id) VALUES (?, ?)
		ON CONFLICT DO NOTHING`, paid, f.blockchainID)
	f.drain(t, payment.Block)
	if credits, holds := confirmedCredits(t, f.db, paid), holdsOf(t, f.db, paid); len(credits) != 1 || len(holds) != 0 {
		t.Fatalf("late work on a payment already told: events %v, holds %+v, want the first event alone", credits, holds)
	}

	f.enable(t, f.second)
	f.drain(t, payment.Block)
	credits, holds := confirmedCredits(t, f.db, paid), holdsOf(t, f.db, paid)
	if len(holds) != 1 || holds[0].AssetID != f.second.String() || holds[0].Amount != "7" {
		t.Fatalf("holds = %+v, want the new coin's 7 alone", holds)
	}
	if len(credits) != 2 || strings.Count(credits[1], "held_payment_id") != 1 || !strings.Contains(credits[1], holds[0].ID) {
		t.Fatalf("the confirmations told %v, want the second to name the new coin's hold", credits)
	}
}

// Sweeps all the money the planner calls confirmed.
type sweepsEverything struct{}

func (sweepsEverything) Price(_ context.Context, candidate sweeps.Candidate) (sweeps.Plan, error) {
	if candidate.Native || candidate.Confirmed.Sign() == 0 {
		return sweeps.Plan{Verdict: sweeps.VerdictZeroBalance, Amount: new(big.Int), MaxFee: new(big.Int)}, nil
	}
	return sweeps.Plan{Verdict: sweeps.VerdictTransfer, Amount: candidate.Confirmed, MaxFee: big.NewInt(1),
		Legs: []sweeps.Leg{{Kind: sweeps.LegTransfer, From: candidate.Source, To: candidate.Treasury,
			Value: new(big.Int), MaxFee: big.NewInt(1)}}}, nil
}

// 6 arrive in a coin the operator enables only later. Until the late pass posts them nobody was told and no hold can
// stand, so a planner pass in between leaves them, and writes no verdict that would leave them for a week; after it the
// hold does, or with the setting off the sweep goes.
func TestACoinEnabledLateIsNotSweptBeforeItsPaymentIsTold(t *testing.T) {
	t.Run("held", func(t *testing.T) { coinEnabledLate(t, true) })
	t.Run("setting off", func(t *testing.T) { coinEnabledLate(t, false) })
}

func coinEnabledLate(t *testing.T, held bool) {
	if held {
		holdPayments(t)
	}
	f := seedEVMArrivalsOn(t, "11155111")
	f.admit(t, f.second)
	payment := f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
		erc20TransferLog(5, f.secondContract, f.stranger, f.customerA, 6_000_000)}, nil)
	paid := f.confirmPayment(t, payment)
	f.enable(t, f.second)
	mustExec(t, f.db, `INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount,
		retain_amount, changed_by, change_reason) VALUES (?, ?, 1, 0, 'holds-test', 'test')
		ON CONFLICT (chain_asset_id) DO UPDATE SET enabled = true, minimum_sweep_amount = 1`, f.second, f.blockchainID)
	// The ledger's ether for the sweep's fee, as an operator adjusts it.
	mustExec(t, f.db, `INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, metadata)
		VALUES (gen_random_uuid(), ?, ?, '{}'::jsonb) ON CONFLICT DO NOTHING`, f.blockchainID, f.native)
	audit := uuid.New()
	mustExec(t, f.db, `INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata,
		occurred_at, created_at) SELECT ?, 'system', 'holds-test', 'holds.seed', 'ledger_account', id::text, '{}'::jsonb,
		now(), now() FROM ledger_accounts WHERE chain_asset_id = ?`, audit, f.native)
	mustExec(t, f.db, `INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
		role, source_type, audit_event_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), id, blockchain_id, chain_asset_id, 'credit', 1, 'adjustment', 'operator_adjustment', ?,
		       'holds-test', now(), now() FROM ledger_accounts WHERE chain_asset_id = ?`, audit, f.native)
	testutil.WithTriggersDisabled(t, f.db, "deposit_wallets", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()`)
	})
	pass := func() sweeps.Outcome {
		t.Helper()
		planner, err := sweeps.NewPlanner(runtimeConnection(t, f.db), func(context.Context) error { return nil },
			"holds-test", map[uuid.UUID]sweeps.Family{f.blockchainID: sweepsEverything{}})
		if err != nil {
			t.Fatal(err)
		}
		outcome, err := planner.RunNow(t.Context(), f.blockchainID)
		if err != nil {
			t.Fatal(err)
		}
		return outcome
	}
	if outcome := pass(); len(outcome.Queued) != 0 || outcome.Reasons[sweeps.ReasonWaiting] == 0 {
		t.Fatalf("a pass before the payment is told: %+v, want nothing queued and waiting", outcome)
	}
	f.drain(t, payment.Block)
	if !held {
		if outcome := pass(); len(outcome.Queued) != 1 {
			t.Fatalf("a pass after the payment is told: %+v, want the sweep", outcome)
		}
		return
	}
	if holds := holdsOf(t, f.db, paid); len(holds) != 1 || holds[0].Amount != "6" {
		t.Fatalf("the late pass left the holds %+v, want the 6", holds)
	}
	if outcome := pass(); len(outcome.Queued) != 0 || outcome.Reasons[sweeps.ReasonPaymentWaits] == 0 {
		t.Fatalf("a pass over the held payment: %+v, want payment_waits", outcome)
	}
	mustExec(t, f.db, `UPDATE payment_holds SET status = 'released', answered_at = clock_timestamp()`)
	if outcome := pass(); len(outcome.Queued) != 1 {
		t.Fatalf("a pass after the release: %+v, want the sweep", outcome)
	}
}

// A payment older than its address: the address's history adds it to a transaction long confirmed. A sweep may count it
// only once the late pass told the shop of it, and with that telling comes its hold.
func TestAPaymentOlderThanItsAddressIsHeldAsItIsTold(t *testing.T) {
	holdPayments(t)
	fixture := seedConfirmedTransactionWithoutVisibility(t)
	confirmThroughTheLateClaim(t, fixture)
	const address = "TJRabPrwbZy45sbavfcjinPJC18kjpRTv8"
	wallet := addCustomer(t, fixture, address, "late-customer", 2)
	addLateEffect(t, fixture, &wallet, address, "7")
	counted := func() string {
		t.Helper()
		var sum string
		if err := fixture.db.Raw(`SELECT trim_scale(money.confirmed)::text
			FROM (SELECT id AS deposit_wallet_id, wallet_id, address FROM deposit_wallets WHERE wallet_id = ?) AS swept
			CROSS JOIN LATERAL (`+sqlfrag.ConfirmedMoney("swept", "?", "TRUE", "9223372036854775807",
			func(address string) string { return address })+`) AS money`,
			wallet, fixture.assetID, fixture.assetID).Row().Scan(&sum); err != nil {
			t.Fatal(err)
		}
		return sum
	}
	if sum := counted(); sum != "0" || len(holdsOf(t, fixture.db, fixture.transactionID)) != 1 {
		t.Fatalf("before the late pass %s count at the new address, want 0 and the first customer's hold alone", sum)
	}
	if err := processNext(t, fixture); err != nil {
		t.Fatal(err)
	}
	holds := holdsOf(t, fixture.db, fixture.transactionID)
	if sum := counted(); sum != "7" || len(holds) != 2 ||
		!slices.ContainsFunc(holds, func(hold paymentHold) bool { return hold.Amount == "7" && hold.Status == "waiting" }) {
		t.Fatalf("after it %s count beside the holds %+v, want 7 and a hold of them", sum, holds)
	}
}
