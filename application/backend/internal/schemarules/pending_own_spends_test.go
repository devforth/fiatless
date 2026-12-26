package schemarules

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
)

// A network for the verdicts: the treasury (index 0), a customer, a token, a hot wallet of ours and a stranger.
type verdictNetwork struct {
	*paymentFixture
	namespace     string
	token         uuid.UUID
	hot, stranger string
	nextIndex     int
}

func seedVerdictNetwork(t *testing.T, db *gorm.DB, namespace string) *verdictNetwork {
	t.Helper()
	addresses := map[string][4]string{
		"tron": {"TVerdictTreasury00000000000000001", "TVerdictCustomerA0000000000000001",
			"TVerdictHotWallet0000000000000001", "TVerdictStranger00000000000000001"},
		"eip155": {"0xAbC0000000000000000000000000000000000a01", "0xDeF0000000000000000000000000000000000a02",
			"0xCdE0000000000000000000000000000000000a04", "0x9990000000000000000000000000000000000a05"},
	}[namespace]
	reference := map[string]string{"tron": "2b6653dc", "eip155": "11155111"}[namespace]
	var f *paymentFixture
	if db == nil {
		f = seedPaymentFixture(t, namespace, reference, addresses[0], addresses[1])
	} else {
		f = seedPaymentFixtureOn(t, db, namespace, reference, addresses[0], addresses[1])
	}
	n := &verdictNetwork{paymentFixture: f, namespace: namespace, hot: addresses[2], stranger: addresses[3], nextIndex: 2}
	n.token = uuid.New()
	standard := map[string]string{"tron": "tron_trc20", "eip155": "evm_erc20"}[namespace]
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision,
			state, deposit_enabled, verified_position
		) SELECT ?, blockchain_id, coin_id, ?, ?, 'atomic_integer', 6, '{}', registered_revision, 'active', true, 1
		    FROM chain_assets WHERE id = ?`, n.token, "verdict-token-"+n.token.String()[:8], standard, f.assetID)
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

// A judged payment is read by its kept verdict and one with none is judged as it is read: either way the view lists what
// a stranger paid, and nothing one of our wallets sent or ended with less of. A pending payment's verdict alone decides
// it; a reverted one's is from the confirmation a reorg took back and decides nothing.
func TestThePaymentsViewAgreesWithTheVerdictsKeptForIt(t *testing.T) {
	n := seedVerdictNetwork(t, nil, "eip155")
	shapes := []struct {
		sender, status string
		moved          []verdictEffect // in an event of status, beside the customer's credit
		unlisted       bool
		token          bool // moved credits the customer a token too
	}{
		{sender: n.stranger},
		{sender: strings.ToLower(n.walletAddress), unlisted: true},
		// No sender, as on Bitcoin: a coin of ours it spends is enough, even with all of it back as change or in an
		// orphaned event.
		{status: "observed", unlisted: true, moved: []verdictEffect{{address: n.hot, amount: "-9", kind: "utxo_spent"}, {address: n.hot, amount: "9"}}},
		{status: "orphaned", unlisted: true, moved: []verdictEffect{{address: n.hot, amount: "-9", kind: "utxo_spent"}}},
		{status: "observed", moved: []verdictEffect{{address: n.stranger, amount: "-9", kind: "utxo_spent"}}},
		{sender: n.stranger, status: "observed", moved: []verdictEffect{{address: n.hot, amount: "-1", kind: "fee"}}, unlisted: true},
		{sender: n.stranger, status: "observed", moved: []verdictEffect{{address: n.hot, amount: "-1", token: true}}},
		{sender: n.stranger, status: "observed", moved: []verdictEffect{{address: n.hot, amount: "-1"}, {address: n.hot, amount: "1"}}},
		{sender: n.stranger, status: "orphaned", moved: []verdictEffect{{address: n.hot, amount: "-1"}}},
		{sender: n.stranger, status: "observed", moved: []verdictEffect{{address: n.depositAddress, amount: "7", token: true}}, token: true},
		// All of it left again: no payment.
		{sender: n.stranger, status: "observed", moved: []verdictEffect{{address: n.depositAddress, amount: "-9"}}, unlisted: true},
	}
	var pending []uuid.UUID
	var settled, strangers []string // the payments to list, each as transaction:asset
	for _, state := range []string{"detected", "confirming", "confirmed", "reverted"} {
		for _, shape := range shapes {
			payment := n.transaction(t, state, shape.sender)
			n.event(t, payment, "observed", verdictEffect{address: n.depositAddress, amount: "9"})
			if shape.moved != nil {
				n.event(t, payment, shape.status, shape.moved...)
			}
			judged := state == "confirmed" || state == "reverted"
			if judged {
				mustExec(t, n.db, sqlfrag.JudgeOwnSpends("payment.id = ?"), payment)
			} else {
				pending = append(pending, payment)
			}
			var listed []string
			if !shape.unlisted {
				listed = append(listed, payment.String()+":"+n.assetID.String())
			}
			if shape.token {
				listed = append(listed, payment.String()+":"+n.token.String())
			}
			strangers = append(strangers, listed...)
			if judged {
				settled = append(settled, listed...)
			}
		}
	}
	mustExec(t, n.db, `UPDATE own_spend_verdicts SET sent_by_own_wallet = NOT sent_by_own_wallet
	                    WHERE chain_transaction_id IN (SELECT id FROM chain_transactions WHERE state = 'reverted')`)
	requireListed := func(when string, want []string) {
		t.Helper()
		var listed []string
		if err := n.db.Raw(`SELECT chain_transaction_id || ':' || chain_asset_id FROM customer_payments`).Scan(&listed).Error; err != nil {
			t.Fatal(err)
		}
		slices.Sort(listed)
		if slices.Sort(want); !slices.Equal(listed, want) {
			t.Errorf("%s: the view lists %v, want %v", when, listed, want)
		}
	}
	requireListed("no pending one judged", strangers)
	// Each column it passes on is the one of the rows it reads.
	mustExec(t, n.db, `UPDATE chain_events SET block_position = 100`)
	var matched int
	if err := n.db.Raw(`
		SELECT count(*) FROM customer_payments AS listed
		  JOIN chain_transactions AS payment ON payment.id = listed.chain_transaction_id
		  JOIN wallet_movements AS movement ON movement.chain_transaction_id = payment.id AND movement.chain_asset_id = listed.chain_asset_id
		   AND listed.id = movement.wallet_id || ':' || movement.chain_asset_id || ':' || payment.id
		  JOIN chain_assets AS asset ON asset.id = movement.chain_asset_id JOIN coins AS coin ON coin.id = asset.coin_id
		 WHERE (listed.tx_hash, listed.symbol, listed.amount, listed.state, listed.current_confirmation_count,
		        listed.required_confirmation_count, listed.remaining_confirmation_count, listed.progress_percent,
		        listed.scanner_stale, listed.sender_address, listed.event_time, listed.block_position, listed.confirmed_at)
		       IS NOT DISTINCT FROM
		       (payment.tx_hash, coin.symbol::text, movement.amount, payment.state, payment.current_confirmation_count,
		        payment.required_confirmation_count, payment.remaining_confirmation_count, payment.progress_percent,
		        payment.scanner_stale, payment.sender_address, movement.event_time, movement.block_position, payment.confirmed_at)`).
		Row().Scan(&matched); err != nil || matched != len(strangers) {
		t.Errorf("%d of %d listed payments show their transaction's and movement's values (%v)", matched, len(strangers), err)
	}
	judgePending(t, n.db, pending...)
	requireListed("every pending one judged", strangers)
	mustExec(t, n.db, `UPDATE own_spend_verdicts SET sent_by_own_wallet = true
	                    WHERE chain_transaction_id IN (SELECT id FROM chain_transactions WHERE state IN ('detected', 'confirming'))`)
	requireListed("every pending verdict turned to ours", settled)
}
