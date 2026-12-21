package schemarules

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
)

// customer_payments as it read before pending verdicts were kept, beside the shipped one as customer_payments_head.
func createHeadPayments(t *testing.T, db *gorm.DB) {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("testdata", "customer_payments_c2c901609.sql"))
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, strings.ReplaceAll(string(text), "public.customer_payments ", "public.customer_payments_head "))
}

// Every row each view lists that the other does not, amounts compared as text too, as the console prints them.
func requireHeadsPayments(t *testing.T, db *gorm.DB, when string) {
	t.Helper()
	for _, pair := range [][2]string{{"customer_payments", "customer_payments_head"},
		{"customer_payments_head", "customer_payments"}} {
		var extra []string
		if err := db.Raw(`
			SELECT row_to_json(listed)::text FROM (
			    SELECT payment.*, payment.amount::text AS amount_text FROM ` + pair[0] + ` AS payment
			    EXCEPT ALL
			    SELECT payment.*, payment.amount::text FROM ` + pair[1] + ` AS payment) AS listed`).
			Scan(&extra).Error; err != nil {
			t.Fatalf("%s: compare %s with %s: %v", when, pair[0], pair[1], err)
		}
		for _, row := range extra {
			t.Errorf("%s: %s lists a row %s does not: %s", when, pair[0], pair[1], row)
		}
	}
}

// A network for the verdicts: the treasury (index 0), customer A asking for the native asset, customer B accepting
// every asset and asking for a token too, a hot wallet of ours and a stranger.
type verdictNetwork struct {
	*paymentFixture
	namespace           string
	token               uuid.UUID
	customerB, hot      string
	hotWalletID         uuid.UUID
	stranger, stranger2 string
	nextIndex           int
}

func seedVerdictNetwork(t *testing.T, db *gorm.DB, namespace string) *verdictNetwork {
	t.Helper()
	addresses := map[string][5]string{
		"tron": {"TVerdictTreasury00000000000000001", "TVerdictCustomerA0000000000000001", "TVerdictCustomerB0000000000000001",
			"TVerdictHotWallet0000000000000001", "TVerdictStranger00000000000000001"},
		"eip155": {"0xAbC0000000000000000000000000000000000a01", "0xDeF0000000000000000000000000000000000a02",
			"0xBcD0000000000000000000000000000000000a03", "0xCdE0000000000000000000000000000000000a04",
			"0x9990000000000000000000000000000000000a05"},
	}[namespace]
	reference := map[string]string{"tron": "2b6653dc", "eip155": "11155111"}[namespace]
	var f *paymentFixture
	if db == nil {
		f = seedPaymentFixture(t, namespace, reference, addresses[0], addresses[1])
	} else {
		f = seedPaymentFixtureOn(t, db, namespace, reference, addresses[0], addresses[1])
	}
	n := &verdictNetwork{paymentFixture: f, namespace: namespace, customerB: addresses[2], hot: addresses[3],
		stranger: addresses[4], stranger2: addresses[4][:len(addresses[4])-1] + "9", nextIndex: 2}
	n.token = uuid.New()
	standard := map[string]string{"tron": "tron_trc20", "eip155": "evm_erc20"}[namespace]
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision,
			state, deposit_enabled, verified_position
		) SELECT ?, blockchain_id, coin_id, ?, ?, 'atomic_integer', 6, '{}', registered_revision, 'active', true, 1
		    FROM chain_assets WHERE id = ?`, n.token, "verdict-token-"+n.token.String()[:8], standard, f.assetID)
	other := n.wallet(t, n.customerB)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by,
			accepts_all_assets
		) VALUES (?, ?, ?, ?, 'default', ?, 'active', 'pending verdicts test', true)`,
		other, f.blockchainID, other, "customer-b-"+other.String()[:8], n.customerB)
	mustExec(t, f.db, `INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id)
	                   VALUES (?, ?, ?)`, other, f.blockchainID, n.token)
	n.hotWalletID = n.wallet(t, n.hot)
	return n
}

// One of our wallets at address, at the custody root's next index.
func (n *verdictNetwork) wallet(t *testing.T, address string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, n.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT ?, ?, meta_id, ?, ? FROM wallets WHERE id = ?`, id, address, n.nextIndex,
		fmt.Sprintf("m/44h/0h/0h/0/%d", n.nextIndex), n.walletID)
	n.nextIndex++
	return id
}

// An address as effects store it: lower case on EVM.
func (n *verdictNetwork) spelled(address string) string {
	if n.namespace == "eip155" {
		return strings.ToLower(address)
	}
	return address
}

// A transaction in state, sent by sender ("" stays NULL), with no events yet.
func (n *verdictNetwork) transaction(t *testing.T, state, sender string) uuid.UUID {
	t.Helper()
	transaction := n.chainTransaction(t, state)
	if sender != "" {
		mustExec(t, n.db, `UPDATE chain_transactions SET sender_address = ? WHERE id = ?`, sender, transaction)
	}
	return transaction
}

// An event of the transaction with status, and its effects as address, asset, amount and kind.
func (n *verdictNetwork) event(t *testing.T, transaction uuid.UUID, status string, effects ...verdictEffect) uuid.UUID {
	t.Helper()
	n.seq++
	event, key := uuid.New(), fmt.Sprintf("verdict:%s:%d", transaction, n.seq)
	mustExec(t, n.db, `
		INSERT INTO chain_events (
			id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, ?, ?, 'transfer', 'indexer', ?, 'provisional', ?,
		          timestamptz '`+balanceViewBlockTime+`' + make_interval(secs => ?))`,
		event, n.blockchainID, transaction, key, key, status, n.revision, n.seq)
	for index, effect := range effects {
		asset := n.assetID
		if effect.token {
			asset = n.token
		}
		kind := effect.kind
		if kind == "" {
			kind = "balance_delta"
		}
		mustExec(t, n.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id, address, amount,
				raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, NULL, ?, ?::numeric, ?, ?)`,
			uuid.New(), n.blockchainID, event, fmt.Sprintf("%s:%d", event, index), index, asset,
			n.spelled(effect.address), effect.amount, effect.amount, kind)
	}
	return event
}

type verdictEffect struct {
	address, amount, kind string
	token                 bool
}

// Keeps the verdicts of every pending transaction given, as the writer's last statement does.
func keepPending(t *testing.T, db *gorm.DB, transactions ...uuid.UUID) {
	t.Helper()
	ids := make([]string, len(transactions))
	for index, transaction := range transactions {
		ids[index] = transaction.String()
	}
	mustExec(t, db, sqlfrag.KeepPendingOwnSpends, "{"+strings.Join(ids, ",")+"}")
}

// The transaction's kept verdicts as text, "" when none are kept.
func keptVerdicts(t *testing.T, db *gorm.DB, transaction uuid.UUID) string {
	t.Helper()
	var kept []string
	if err := db.Raw(`SELECT verdicts::text FROM pending_own_spend_verdicts WHERE chain_transaction_id = ?`,
		transaction).Scan(&kept).Error; err != nil {
		t.Fatal(err)
	}
	if len(kept) == 0 {
		return ""
	}
	return kept[0]
}

// Every pending transaction of the database.
func pendingTransactions(t *testing.T, db *gorm.DB) []uuid.UUID {
	t.Helper()
	var ids []uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_transactions WHERE state IN ('detected', 'confirming') ORDER BY id`).
		Scan(&ids).Error; err != nil {
		t.Fatal(err)
	}
	return ids
}

// The runbook's check of the kept verdicts lists nothing.
func requireVerdictsCurrent(t *testing.T, db *gorm.DB, when string) {
	t.Helper()
	var drifted []string
	if err := db.Raw(`SELECT row_to_json(drifted)::text FROM (` +
		strings.TrimSuffix(strings.TrimSpace(runbookLedgerSQL(t, "-- Pending payments whose kept own-spend verdicts")), ";") +
		`) AS drifted`).Scan(&drifted).Error; err != nil {
		t.Fatalf("%s: the runbook's check: %v", when, err)
	}
	for _, row := range drifted {
		t.Errorf("%s: a kept verdict is not its rule: %s", when, row)
	}
}

// Shapes that tell an arm's rows apart: credits and debits of two assets to each customer, fees and spent coins, an
// orphaned event, senders that are NULL, the treasury, a customer, a hot wallet, a stranger or (EVM) the treasury in
// lower case, in every state, a confirmed one with its stored verdict, and a third of the pending ones kept. After each
// change through a forget's trigger, and each keep, the view lists what the view before kept verdicts listed.
func TestCustomerPaymentsListWhatHeadsViewListed(t *testing.T) {
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(uint64(seed), 7))
	tron := seedVerdictNetwork(t, nil, "tron")
	db := tron.db
	evm := seedVerdictNetwork(t, db, "eip155")
	createHeadPayments(t, db)
	for _, n := range []*verdictNetwork{tron, evm} {
		for range 40 {
			n.randomPayment(t, rng)
		}
	}
	keepThird := func() {
		var some []uuid.UUID
		for _, id := range pendingTransactions(t, db) {
			if rng.IntN(3) == 0 {
				some = append(some, id)
			}
		}
		keepPending(t, db, some...)
	}
	keepThird()
	requireHeadsPayments(t, db, "a third kept")
	keepPending(t, db, pendingTransactions(t, db)...)
	requireHeadsPayments(t, db, "all kept")
	mustExec(t, db, `DELETE FROM pending_own_spend_verdicts`)
	requireHeadsPayments(t, db, "none kept")
	keepThird()
	for step := range 60 {
		n := []*verdictNetwork{tron, evm}[rng.IntN(2)]
		change := n.randomChange(t, rng)
		when := fmt.Sprintf("step %d, %s on %s", step, change, n.namespace)
		// As each confirmation stores it; the check after the test compares them with the rule now.
		mustExec(t, db, sqlfrag.JudgeOwnSpends("payment.state = 'confirmed'"))
		requireVerdictsCurrent(t, db, when)
		requireHeadsPayments(t, db, when)
		keepThird()
		requireHeadsPayments(t, db, when+", kept again")
		if t.Failed() {
			t.FailNow()
		}
	}
}

// A payment in a random state from a random sender, crediting a customer, with random debits, fees and spends.
func (n *verdictNetwork) randomPayment(t *testing.T, rng *rand.Rand) uuid.UUID {
	t.Helper()
	state := []string{"detected", "detected", "confirming", "confirmed", "reverted"}[rng.IntN(5)]
	senders := []string{"", n.walletAddress, n.depositAddress, n.customerB, n.hot, n.stranger}
	if n.namespace == "eip155" {
		senders = append(senders, strings.ToLower(n.walletAddress))
	}
	transaction := n.transaction(t, state, senders[rng.IntN(len(senders))])
	for range 1 + rng.IntN(2) {
		effects := []verdictEffect{{address: n.randomAddress(rng, true), amount: fmt.Sprint(1 + rng.IntN(9)),
			token: rng.IntN(3) == 0}}
		if rng.IntN(2) == 0 {
			kind := []string{"balance_delta", "fee", "utxo_spent"}[rng.IntN(3)]
			effects = append(effects, verdictEffect{address: n.randomAddress(rng, false),
				amount: fmt.Sprint(-1 - rng.IntN(9)), kind: kind, token: rng.IntN(3) == 0})
		}
		status := []string{"observed", "canonical", "orphaned"}[rng.IntN(3)]
		n.event(t, transaction, status, effects...)
	}
	if state == "confirmed" {
		mustExec(t, n.db, sqlfrag.JudgeOwnSpends("payment.id = ?"), transaction)
	}
	return transaction
}

// A customer for a credit; any address of ours or a stranger's for a debit.
func (n *verdictNetwork) randomAddress(rng *rand.Rand, credit bool) string {
	if credit {
		return []string{n.depositAddress, n.customerB, n.depositAddress, n.customerB, n.stranger}[rng.IntN(5)]
	}
	return []string{n.walletAddress, n.depositAddress, n.customerB, n.hot, n.stranger, n.stranger2}[rng.IntN(6)]
}

// One input change through a forget's trigger, named.
func (n *verdictNetwork) randomChange(t *testing.T, rng *rand.Rand) string {
	t.Helper()
	pick := func(query string, args ...any) uuid.UUID {
		var ids []uuid.UUID
		if err := n.db.Raw(query, args...).Scan(&ids).Error; err != nil {
			t.Fatal(err)
		}
		if len(ids) == 0 {
			return uuid.Nil
		}
		return ids[rng.IntN(len(ids))]
	}
	pending := pick(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND state IN ('detected', 'confirming')
	                  ORDER BY id`, n.blockchainID)
	event := pick(`SELECT event.id FROM chain_events AS event JOIN chain_transactions AS payment
	                 ON payment.id = event.chain_transaction_id
	                WHERE payment.blockchain_id = ? AND payment.state IN ('detected', 'confirming') ORDER BY 1`,
		n.blockchainID)
	effect := pick(`SELECT effect.id FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
	                 JOIN chain_transactions AS payment ON payment.id = event.chain_transaction_id
	                WHERE payment.blockchain_id = ? AND payment.state IN ('detected', 'confirming') ORDER BY 1`,
		n.blockchainID)
	switch rng.IntN(10) {
	case 0:
		n.randomPayment(t, rng)
		return "a payment written"
	case 1:
		if event != uuid.Nil {
			n.event(t, pending, "observed", verdictEffect{address: n.randomAddress(rng, false), amount: "-2"})
			return "an effect added"
		}
	case 2:
		if event != uuid.Nil {
			mustExec(t, n.db, `UPDATE chain_events SET status = CASE WHEN status = 'orphaned' THEN 'observed'
			                   ELSE 'orphaned' END WHERE id = ?`, event)
			return "an event orphaned or restored"
		}
	case 3:
		if effect != uuid.Nil {
			mustExec(t, n.db, `UPDATE chain_effects SET address = ? WHERE id = ?`,
				n.spelled(n.randomAddress(rng, false)), effect)
			return "an effect's address moved"
		}
	case 4:
		if effect != uuid.Nil {
			mustExec(t, n.db, `UPDATE chain_effects SET amount = -amount, raw_amount = (-amount)::text WHERE id = ?`,
				effect)
			return "an effect's amount moved"
		}
	case 5:
		address := []string{n.stranger, n.stranger2}[rng.IntN(2)]
		var held int64
		if err := n.db.Raw(`SELECT count(*) FROM wallets WHERE address = ?`, address).Scan(&held).Error; err != nil {
			t.Fatal(err)
		}
		if held == 0 {
			n.wallet(t, address)
			return "a wallet at a stranger's address"
		}
		mustExec(t, n.db, `DELETE FROM wallets WHERE address = ?`, address)
		return "a wallet deleted"
	case 6:
		if pending != uuid.Nil {
			sender := []any{nil, n.walletAddress, n.hot, n.stranger, n.stranger2}[rng.IntN(5)]
			mustExec(t, n.db, `UPDATE chain_transactions SET sender_address = ? WHERE id = ?`, sender, pending)
			return "a sender changed"
		}
	case 7:
		if pending != uuid.Nil {
			n.confirm(t, pending)
			mustExec(t, n.db, sqlfrag.JudgeOwnSpends("payment.id = ?"), pending)
			return "a payment confirmed"
		}
	case 8:
		mustExec(t, n.db, `UPDATE wallets SET address = CASE WHEN address = ? THEN ? ELSE ? END WHERE id = ?`,
			n.hot, n.stranger2+"8", n.hot, n.hotWalletID)
		return "the hot wallet moved"
	case 9:
		if effect != uuid.Nil {
			mustExec(t, n.db, `DELETE FROM chain_effects WHERE id = ?`, effect)
			return "an effect deleted"
		}
	}
	return "nothing"
}

// The transaction as the worker leaves it confirmed.
func (n *verdictNetwork) confirm(t *testing.T, transaction uuid.UUID) {
	t.Helper()
	mustExec(t, n.db, `
		UPDATE chain_transactions
		   SET state = 'confirmed', inclusion_position = 100, required_position = 101, current_confirmation_count = 2,
		       remaining_confirmation_count = 0, progress_percent = 100, confirmed_at = now()
		 WHERE id = ?`, transaction)
}

// The pending payments a change is made to: P from the stranger crediting customer A natively (event e1) and customer
// B in the token (event e2); Q with no sender, the second stranger's debit crediting customer A; H sent by our hot
// wallet. All kept before each change.
type hookPayments struct {
	p, q, h          uuid.UUID
	e1, e2, f1       uuid.UUID
	debit, credit    uuid.UUID
	freshAddressSeed string
}

func (n *verdictNetwork) hookPayments(t *testing.T) hookPayments {
	t.Helper()
	var h hookPayments
	h.p = n.transaction(t, "detected", n.spelled(n.stranger))
	h.e1 = n.event(t, h.p, "observed", verdictEffect{address: n.stranger, amount: "-5"},
		verdictEffect{address: n.depositAddress, amount: "5"})
	h.e2 = n.event(t, h.p, "observed", verdictEffect{address: n.stranger, amount: "-3", token: true},
		verdictEffect{address: n.customerB, amount: "3", token: true})
	h.q = n.transaction(t, "detected", "")
	h.f1 = n.event(t, h.q, "observed", verdictEffect{address: n.stranger2, amount: "-4"},
		verdictEffect{address: n.depositAddress, amount: "4"})
	h.h = n.transaction(t, "detected", n.spelled(n.hot))
	n.event(t, h.h, "observed", verdictEffect{address: n.hot, amount: "-2"},
		verdictEffect{address: n.depositAddress, amount: "2"})
	if err := n.db.Raw(`SELECT id FROM chain_effects WHERE event_id = ? AND amount < 0`, h.e1).Row().
		Scan(&h.debit); err != nil {
		t.Fatal(err)
	}
	if err := n.db.Raw(`SELECT id FROM chain_effects WHERE event_id = ? AND amount > 0`, h.e1).Row().
		Scan(&h.credit); err != nil {
		t.Fatal(err)
	}
	return h
}

// Each change to what a kept verdict was judged from drops it, from the payments it can change; a change the rule does
// not read keeps it. The view lists what head's did after the change, and again once every pending one is kept.
func TestAPendingVerdictGoesWhenWhatItWasJudgedFromChanges(t *testing.T) {
	t.Parallel()
	for _, change := range []struct {
		name      string
		namespace string
		// Which of P, Q and H keep their row after the change.
		keeps  string
		change func(*testing.T, *verdictNetwork, hookPayments)
	}{
		{"an effect added", "tron", "QH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			n.event(t, h.p, "observed", verdictEffect{address: n.walletAddress, amount: "-1"})
		}},
		{"an effect's address moved", "tron", "QH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `UPDATE chain_effects SET address = ? WHERE id = ?`, n.walletAddress, h.debit)
		}},
		{"an effect's amount moved", "tron", "QH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `UPDATE chain_effects SET amount = 5, raw_amount = '5' WHERE id = ?`, h.debit)
		}},
		{"an effect's asset moved", "tron", "QH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `UPDATE chain_effects SET chain_asset_id = ? WHERE id = ?`, n.token, h.credit)
		}},
		{"an effect moved to another payment's event", "tron", "H", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `UPDATE chain_effects SET event_id = ?, effect_index = 9, effect_key = 'moved' WHERE id = ?`,
				h.f1, h.debit)
		}},
		{"an effect deleted", "tron", "QH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `DELETE FROM chain_effects WHERE id = ?`, h.debit)
		}},
		{"an event orphaned", "tron", "QH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `UPDATE chain_events SET status = 'orphaned' WHERE id = ?`, h.e1)
		}},
		{"an event restored", "tron", "QH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `UPDATE chain_events SET status = 'orphaned' WHERE id = ?`, h.e1)
			keepPending(t, n.db, h.p)
			if keptVerdicts(t, n.db, h.p) == "" {
				t.Fatal("P was not kept again with its event orphaned")
			}
			mustExec(t, n.db, `UPDATE chain_events SET status = 'observed' WHERE id = ?`, h.e1)
		}},
		{"an event moved to another payment", "tron", "H", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `UPDATE chain_events SET chain_transaction_id = ? WHERE id = ?`, h.q, h.e2)
		}},
		{"the sender changed", "tron", "QH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `UPDATE chain_transactions SET sender_address = ? WHERE id = ?`, n.walletAddress, h.p)
		}},
		{"confirmed", "tron", "QH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			n.confirm(t, h.p)
			mustExec(t, n.db, sqlfrag.JudgeOwnSpends("payment.id = ?"), h.p)
		}},
		{"reverted, then detected again", "tron", "QH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `UPDATE chain_transactions SET state = 'reverted', reverted_at = now() WHERE id = ?`, h.p)
			mustExec(t, n.db, `UPDATE chain_transactions SET state = 'detected', reverted_at = NULL WHERE id = ?`, h.p)
		}},
		{"a wallet at the sender's address", "tron", "QH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			n.wallet(t, n.stranger)
		}},
		{"a wallet at a spender's address, the sender unknown", "tron", "PH",
			func(t *testing.T, n *verdictNetwork, h hookPayments) { n.wallet(t, n.stranger2) }},
		{"a wallet at the sender's address in EIP-55", "eip155", "QH",
			func(t *testing.T, n *verdictNetwork, h hookPayments) {
				n.wallet(t, "0x"+strings.ToUpper(n.stranger[2:]))
			}},
		{"a wallet at a spender's address in EIP-55", "eip155", "PH",
			func(t *testing.T, n *verdictNetwork, h hookPayments) {
				n.wallet(t, "0x"+strings.ToUpper(n.stranger2[2:]))
			}},
		// The sender alone names the address: it pays nothing the payment moves.
		{"a wallet at the address of a sender paying nothing, in EIP-55", "eip155", "PQH",
			func(t *testing.T, n *verdictNetwork, h hookPayments) {
				const sender = "0x7770000000000000000000000000000000000a07"
				s := n.transaction(t, "detected", sender)
				n.event(t, s, "observed", verdictEffect{address: n.stranger2, amount: "-6"},
					verdictEffect{address: n.depositAddress, amount: "6"})
				keepPending(t, n.db, s)
				if keptVerdicts(t, n.db, s) == "" {
					t.Fatal("the payment was not kept")
				}
				n.wallet(t, "0x"+strings.ToUpper(sender[2:]))
				if keptVerdicts(t, n.db, s) != "" {
					t.Error("a wallet at its sender's address in another case left the payment's verdicts kept")
				}
			}},
		{"a wallet deleted", "tron", "PQ", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `DELETE FROM wallets WHERE id = ?`, n.hotWalletID)
		}},
		{"a wallet's address changed", "tron", "Q", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `UPDATE wallets SET address = ? WHERE id = ?`, n.stranger, n.hotWalletID)
		}},
		{"the wallet root moved to another network", "tron", "", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			other := uuid.New()
			mustExec(t, n.db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
			                   SELECT ?, chain_id, 'Verdict root move', symbol, 'mainnet' FROM blockchains WHERE id = ?`,
				other, n.blockchainID)
			mustExec(t, n.db, `UPDATE wallet_meta SET blockchain_id = ? WHERE blockchain_id = ?`, other, n.blockchainID)
			for name, payment := range map[string]uuid.UUID{"P": h.p, "Q": h.q, "H": h.h} {
				if keptVerdicts(t, n.db, payment) != "" {
					t.Errorf("with the root moved away, %s keeps its verdicts", name)
				}
			}
			// Back where its deposit addresses are, which no root ever leaves.
			keepPending(t, n.db, h.p, h.q, h.h)
			mustExec(t, n.db, `UPDATE wallet_meta SET blockchain_id = ? WHERE blockchain_id = ?`, n.blockchainID, other)
		}},
		{"the network's family changed", "tron", "", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `ALTER TABLE chain_runtime_identities DISABLE TRIGGER chain_runtime_identities_immutable`)
			mustExec(t, n.db, `UPDATE chain_runtime_identities SET namespace = 'eip155', reference = '1' WHERE blockchain_id = ?`,
				n.blockchainID)
			mustExec(t, n.db, `ALTER TABLE chain_runtime_identities ENABLE TRIGGER chain_runtime_identities_immutable`)
		}},
		// The rule reads none of these.
		{"an effect's wallet named", "tron", "PQH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `UPDATE chain_effects SET wallet_id = (SELECT wallet_id FROM deposit_wallets WHERE id = ?)
			                    WHERE id = ?`, n.depositID, h.credit)
		}},
		{"an event promoted and re-anchored", "tron", "PQH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `UPDATE chain_events SET status = 'canonical', finality = 'confirmed', block_position = 100,
			                   event_time = now() WHERE id = ?`, h.e1)
		}},
		{"a confirmation counted", "tron", "PQH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			mustExec(t, n.db, `
				UPDATE chain_transactions
				   SET state = 'confirming', inclusion_position = 100, required_position = 101,
				       current_confirmation_count = 1, remaining_confirmation_count = 1, progress_percent = 50
				 WHERE id = ?`, h.p)
		}},
		{"a wallet at a fresh address", "tron", "PQH", func(t *testing.T, n *verdictNetwork, h hookPayments) {
			n.wallet(t, "TVerdictFresh0000000000000000001")
		}},
		// A reused address: its history names only confirmed transactions, so the wallet waits on none of them.
		{"a wallet at an address with only confirmed history", "tron", "PQH",
			func(t *testing.T, n *verdictNetwork, h hookPayments) {
				const reused = "TVerdictReused000000000000000001"
				settled := n.transaction(t, "detected", reused)
				n.event(t, settled, "observed", verdictEffect{address: reused, amount: "-3"},
					verdictEffect{address: n.depositAddress, amount: "3"})
				n.confirm(t, settled)
				held := n.db.Begin()
				defer held.Rollback()
				mustExec(t, held, `SELECT id FROM chain_transactions WHERE blockchain_id = ? FOR NO KEY UPDATE`,
					n.blockchainID)
				if err := n.db.Transaction(func(tx *gorm.DB) error {
					if err := tx.Exec(`SET LOCAL lock_timeout = '2s'`).Error; err != nil {
						return err
					}
					return tx.Exec(`
						INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
						SELECT gen_random_uuid(), ?, meta_id, ?, ? FROM wallets WHERE id = ?`, reused, n.nextIndex,
						fmt.Sprintf("m/44h/0h/0h/0/%d", n.nextIndex), n.walletID).Error
				}); err != nil {
					t.Errorf("a wallet at an address with only confirmed history waited on a transaction: %v", err)
				}
				n.nextIndex++
			}},
	} {
		t.Run(change.name, func(t *testing.T) {
			t.Parallel()
			n := seedVerdictNetwork(t, nil, change.namespace)
			createHeadPayments(t, n.db)
			h := n.hookPayments(t)
			keepPending(t, n.db, h.p, h.q, h.h)
			for name, payment := range map[string]uuid.UUID{"P": h.p, "Q": h.q, "H": h.h} {
				if keptVerdicts(t, n.db, payment) == "" {
					t.Fatalf("%s was not kept", name)
				}
			}
			change.change(t, n, h)
			for name, payment := range map[string]uuid.UUID{"P": h.p, "Q": h.q, "H": h.h} {
				if kept, want := keptVerdicts(t, n.db, payment) != "", strings.Contains(change.keeps, name); kept != want {
					t.Errorf("after %s, %s keeps its verdicts = %t, want %t", change.name, name, kept, want)
				}
			}
			requireVerdictsCurrent(t, n.db, change.name)
			requireHeadsPayments(t, n.db, change.name)
			keepPending(t, n.db, pendingTransactions(t, n.db)...)
			requireVerdictsCurrent(t, n.db, change.name+", kept again")
			requireHeadsPayments(t, n.db, change.name+", kept again")
		})
	}
}

// The runbook's check lists a kept verdict a change got past its trigger, and one left on a confirmed payment; its
// rebuild keeps every pending payment again, and deleting the kept list loses nothing the view lists.
func TestTheRunbookFindsAndRebuildsDriftedPendingVerdicts(t *testing.T) {
	t.Parallel()
	n := seedVerdictNetwork(t, nil, "tron")
	createHeadPayments(t, n.db)
	h := n.hookPayments(t)
	keepPending(t, n.db, h.p, h.q, h.h)
	requireVerdictsCurrent(t, n.db, "kept")
	mustExec(t, n.db, `ALTER TABLE chain_effects DISABLE TRIGGER chain_effects_forget_moved_pending_own_spends`)
	mustExec(t, n.db, `UPDATE chain_effects SET address = ? WHERE id = ?`, n.walletAddress, h.debit)
	mustExec(t, n.db, `ALTER TABLE chain_effects ENABLE TRIGGER chain_effects_forget_moved_pending_own_spends`)
	mustExec(t, n.db, `ALTER TABLE chain_transactions DISABLE TRIGGER chain_transactions_forget_pending_own_spends`)
	n.confirm(t, h.q)
	mustExec(t, n.db, sqlfrag.JudgeOwnSpends("payment.id = ?"), h.q)
	mustExec(t, n.db, `ALTER TABLE chain_transactions ENABLE TRIGGER chain_transactions_forget_pending_own_spends`)
	var drifted []uuid.UUID
	if err := n.db.Raw(`SELECT drifted.chain_transaction_id FROM (` +
		strings.TrimSuffix(strings.TrimSpace(runbookLedgerSQL(t, "-- Pending payments whose kept own-spend verdicts")), ";") +
		`) AS drifted ORDER BY 1`).Scan(&drifted).Error; err != nil {
		t.Fatal(err)
	}
	want := []uuid.UUID{h.p, h.q}
	if want[0].String() > want[1].String() {
		want[0], want[1] = want[1], want[0]
	}
	if fmt.Sprint(drifted) != fmt.Sprint(want) {
		t.Fatalf("the runbook's check lists %v, want P and Q %v", drifted, want)
	}

	rebuild := strings.TrimSpace(runbookLedgerSQL(t, "BEGIN;\nSELECT public.forget_pending_own_spends("))
	mustExec(t, n.db, rebuild)
	requireVerdictsCurrent(t, n.db, "rebuilt")
	for name, payment := range map[string]uuid.UUID{"P": h.p, "H": h.h} {
		if keptVerdicts(t, n.db, payment) == "" {
			t.Errorf("the rebuild kept no verdicts for %s", name)
		}
	}
	requireHeadsPayments(t, n.db, "rebuilt")

	mustExec(t, n.db, `DELETE FROM pending_own_spend_verdicts`)
	requireHeadsPayments(t, n.db, "the kept list deleted")
}

// The runbook's check and rebuild judge by sqlfrag's rule and keep as the writer does, word for word.
func TestTheRunbookJudgesPendingVerdictsByTheRule(t *testing.T) {
	flat := func(text string) string {
		return strings.Join(strings.Fields(strings.ReplaceAll(text, "public.", "")), " ")
	}
	check := flat(runbookLedgerSQL(t, "-- Pending payments whose kept own-spend verdicts"))
	if rule := flat(sqlfrag.SentByOwnWallet("payment", "moved.chain_asset_id")); !strings.Contains(check, rule) {
		t.Errorf("the runbook's check does not judge by sqlfrag.SentByOwnWallet:\ncheck: %s\nrule: %s", check, rule)
	}
	rebuild := flat(runbookLedgerSQL(t, "BEGIN;\nSELECT public.forget_pending_own_spends("))
	keep := flat(strings.Replace(sqlfrag.KeepPendingOwnSpends, "?", "ARRAY(SELECT payment.id FROM "+
		"chain_transactions AS payment WHERE payment.state IN ('detected', 'confirming'))", 1))
	if !strings.Contains(rebuild, keep) {
		t.Errorf("the runbook's rebuild does not keep as sqlfrag.KeepPendingOwnSpends:\nrebuild: %s\nkeep: %s",
			rebuild, keep)
	}
}
