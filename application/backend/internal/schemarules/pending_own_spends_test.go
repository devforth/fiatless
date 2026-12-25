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

// customer_payments as it read before pending verdicts were stored, beside the shipped one as customer_payments_head.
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

// A network for the verdicts: the treasury (index 0), customers A and B, a token, a hot wallet of ours and a
// stranger.
type verdictNetwork struct {
	*paymentFixture
	namespace           string
	token               uuid.UUID
	customerB, hot      string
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
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by
		) VALUES (?, ?, ?, ?, 'default', ?, 'active', 'pending verdicts test')`,
		other, f.blockchainID, other, "customer-b-"+other.String()[:8], n.customerB)
	n.wallet(t, n.hot)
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

// Stores the verdicts of every pending transaction given, as the writer's last statement does.
func judgePending(t *testing.T, db *gorm.DB, transactions ...uuid.UUID) {
	t.Helper()
	ids := make([]string, len(transactions))
	for index, transaction := range transactions {
		ids[index] = transaction.String()
	}
	mustExec(t, db, sqlfrag.JudgePendingOwnSpends, "{"+strings.Join(ids, ",")+"}")
}

// Shapes that tell an arm's rows apart: credits and debits of two assets to each customer, fees and spent coins, an
// orphaned event, senders that are NULL, the treasury, a customer, a hot wallet, a stranger or (EVM) the treasury in
// lower case, in every state, a confirmed one with its stored verdict and a reverted one with the opposite of its rule,
// from the confirmation a reorg took back. With no pending one judged, a third and all, the view lists what the view
// before pending verdicts listed, and a judged payment is read by its stored verdict alone.
func TestCustomerPaymentsListWhatHeadsViewListed(t *testing.T) {
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(uint64(seed), 7))
	tron := seedVerdictNetwork(t, nil, "tron")
	db := tron.db
	evm := seedVerdictNetwork(t, db, "eip155")
	createHeadPayments(t, db)
	var pending []uuid.UUID
	for range 120 {
		for _, n := range []*verdictNetwork{tron, evm} {
			if id, state := n.randomPayment(t, rng); state == "detected" || state == "confirming" {
				pending = append(pending, id)
			}
		}
	}
	requireHeadsPayments(t, db, "none judged")
	judgePending(t, db, pending[:len(pending)/3]...)
	requireHeadsPayments(t, db, "a third judged")
	judgePending(t, db, pending...)
	requireHeadsPayments(t, db, "all judged")

	var listed, turned int64
	const count = `SELECT count(*) FROM customer_payments WHERE state IN ('detected', 'confirming')`
	if err := db.Raw(count).Row().Scan(&listed); err != nil || listed == 0 {
		t.Fatalf("the view lists %d pending payments (%v), want some", listed, err)
	}
	mustExec(t, db, `UPDATE own_spend_verdicts SET sent_by_own_wallet = true WHERE chain_transaction_id IN (
	                  SELECT id FROM chain_transactions WHERE state IN ('detected', 'confirming'))`)
	if err := db.Raw(count).Row().Scan(&turned); err != nil || turned != 0 {
		t.Errorf("with every pending verdict turned to ours, the view lists %d pending payments (%v), want none", turned, err)
	}
}

// A payment in a random state from a random sender, crediting a customer, with random debits, fees and spends.
func (n *verdictNetwork) randomPayment(t *testing.T, rng *rand.Rand) (uuid.UUID, string) {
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
	if state == "confirmed" || state == "reverted" {
		mustExec(t, n.db, sqlfrag.JudgeOwnSpends("payment.id = ?"), transaction)
	}
	if state == "reverted" {
		mustExec(t, n.db, `UPDATE own_spend_verdicts SET sent_by_own_wallet = NOT sent_by_own_wallet
		                    WHERE chain_transaction_id = ?`, transaction)
	}
	return transaction, state
}

// A customer for a credit; any address of ours or a stranger's for a debit.
func (n *verdictNetwork) randomAddress(rng *rand.Rand, credit bool) string {
	if credit {
		return []string{n.depositAddress, n.customerB, n.depositAddress, n.customerB, n.stranger}[rng.IntN(5)]
	}
	return []string{n.walletAddress, n.depositAddress, n.customerB, n.hot, n.stranger, n.stranger2}[rng.IntN(6)]
}
