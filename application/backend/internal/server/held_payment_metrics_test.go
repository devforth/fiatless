package server

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const moneyShop = "0x00000000000000000000000000000000000000d4"

// A payment of 20 that confirmed ago and its hold as set leaves it.
func (n *moneyNetwork) heldPayment(t *testing.T, wallet moneyWallet, ago time.Duration, set string) uuid.UUID {
	t.Helper()
	payment := n.transaction(t, n.hash(), "confirmed", true, ago)
	n.effect(t, payment, wallet, "balance_delta", "20", "canonical", "confirmed", ago)
	testutil.HoldPayment(t, n.db, payment, wallet.depositID, n.assetID)
	var hold uuid.UUID
	testutil.WithTriggersDisabled(t, n.db, "payment_holds", func(tx *gorm.DB) {
		if err := tx.Raw(`UPDATE payment_holds SET `+set+` WHERE chain_transaction_id = ? RETURNING id`, payment).
			Row().Scan(&hold); err != nil {
			t.Fatal(err)
		}
	})
	return hold
}

// The hold's paid send, made ago, on transaction.
func (n *moneyNetwork) paidSend(t *testing.T, hold, transaction uuid.UUID, ago time.Duration) (id uuid.UUID) {
	t.Helper()
	testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
		id = testutil.QueueSend(t, tx, hold, "20", "1000000")
		testutil.MustExec(t, tx, `
			UPDATE withdrawals SET status = 'confirmed', next_attempt_at = NULL, tx_hash = landed.tx_hash,
			       chain_transaction_id = landed.id, broadcast_at = clock_timestamp(), completed_at = clock_timestamp(),
			       created_at = now() - make_interval(secs => ?)
			  FROM chain_transactions AS landed WHERE landed.id = ? AND withdrawals.id = ?`, ago.Seconds(), transaction, id)
	})
	return id
}

// A payment that went to the shop's address owes no sweep, and its send swept nothing else at the address.
func TestTheUnsweptGaugeOwesNoSweepOfAPaymentSentAway(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	n.sweepPolicy(t)
	wallet := n.depositWallet(t)
	hold := n.heldPayment(t, wallet, 3*time.Hour,
		`status = 'returned', destination_address = '`+moneyShop+`', answered_at = now() - interval '150 minutes'`)
	n.paidSend(t, hold, n.transaction(t, n.hash(), "confirmed", true, time.Hour), 2*time.Hour)
	requireNoGauge(t, renderAsRuntime(t, db, nil), unsweptSeries(n))
	n.deposit(t, wallet, 4*time.Hour)
	requireGauge(t, renderAsRuntime(t, db, nil), unsweptSeries(n), (150 * time.Minute).Seconds(), ageSlack)
}

// A paid send a reorg took is a payment the chain does not hold: the gauge that names such payouts names it.
func TestTheOffChainGaugeCountsAPaymentSentAway(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	series := `fiatless_payouts_off_chain{network="` + n.code() + `",network_id="` + n.blockchainID.String() + `"}`
	for nonce, state := range []string{"confirmed", "reverted"} {
		hold := n.heldPayment(t, n.depositWallet(t), 3*time.Hour,
			`status = 'returned', destination_address = '`+moneyShop+`', answered_at = now()`)
		n.allocateNonce(t, n.paidSend(t, hold, n.transaction(t, n.hash(), state, true, time.Hour), time.Hour), nonce+1)
		if nonce == 0 {
			requireNoGauge(t, renderAsRuntime(t, db, nil), series)
		}
	}
	requireGauge(t, renderAsRuntime(t, db, nil), series, 1, 0)
	// Its nonce is another transaction's: the money never arrives, and a person has to hear of it.
	n.takeNonces(t, "{2}")
	requireGauge(t, renderAsRuntime(t, db, nil), series, 1, 0)
}

// Held payments sent to an address share the payout limits, so the approval gauges count them: by the answer's time,
// while on their way or paid, what no person let through apart from what one person sent or approved.
func TestTheApprovalGaugesCountHeldPaymentsSentAway(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	payout := n.payout(t, "queued", time.Minute, 0, "")
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET usd_value = 1 WHERE id = ?`, payout)
	})
	for _, set := range []string{
		`status = 'sending', usd_value = 10, answered_at = now() - interval '1 hour'`,
		`status = 'returned', usd_value = 100, answered_at = now() - interval '23 hours 59 minutes'`,
		`status = 'returned', usd_value = 1000, answered_at = now() - interval '24 hours 1 minute'`,
		`status = 'sending', usd_value = 10000, answered_at = now(), approved_by = 'owner@example.test'`,
		`status = 'returned', usd_value = 20000, answered_at = now(), approved_by = 'owner@example.test'`,
		`status = 'returned', answered_at = now() - interval '11 minutes', approved_by = 'owner@example.test'`,
		`status = 'sending', answered_at = now(), approved_by = 'other@example.test'`,
		`status = 'needs_approval', usd_value = 100000, answered_at = now() - interval '2 hours'`,
	} {
		n.heldPayment(t, n.depositWallet(t), 30*time.Hour, `destination_address = '`+moneyShop+`', `+set)
	}
	n.heldPayment(t, n.depositWallet(t), 30*time.Hour, `answered_at = now() - interval '5 hours', reason = 'token_refused'`)
	// A reorg took this one's payment: nobody can approve it.
	n.heldPayment(t, n.depositWallet(t), 30*time.Hour, `destination_address = '`+moneyShop+`', status = 'needs_approval',
		answered_at = now() - interval '6 hours', chain_transaction_id = '`+
		n.transaction(t, n.hash(), "reverted", true, 30*time.Hour).String()+`'`)
	rendered := renderAsRuntime(t, db, nil)
	requireGauge(t, rendered, "fiatless_payouts_without_approval_usd_24h", 111, 0)
	requireGauge(t, rendered, "fiatless_payouts_approved_usd_today", 30000, 0)
	requireGauge(t, rendered, "fiatless_payout_approvals_by_one_person_10m", 2, 0)
	// The owner's approval of a payout is one more by the same person.
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET approval_reason = 'over a limit', approved_by = 'owner@example.test',
			approved_at = now() WHERE id = ?`, payout)
	})
	rendered = renderAsRuntime(t, db, nil)
	requireGauge(t, rendered, "fiatless_payouts_approved_usd_today", 30001, 0)
	requireGauge(t, rendered, "fiatless_payout_approvals_by_one_person_10m", 3, 0)
	var usd float64
	if err := db.Raw(`SELECT sum(sum) FROM (` + strings.TrimSuffix(strings.TrimSpace(
		runbookSQL(t, "alerts/payouts.md", "-- Who approved what today")), ";") + `) AS approvals WHERE approved_by = 'owner@example.test'`).
		Row().Scan(&usd); err != nil || usd != 30001 {
		t.Fatalf("the runbook counts %v USD of the owner's approvals today (%v), want 30001", usd, err)
	}
	requireGauge(t, rendered, "fiatless_payouts_awaiting_approval", 1, 0)
	requireGauge(t, rendered, "fiatless_payout_approval_oldest_wait_seconds", 7200, 60)
}

// The consolidation alerts are about the network's one run into the treasury: a held Bitcoin payment on its way to the
// shop's address is none.
func TestTheConsolidationGaugeLeavesHeldPaymentsOut(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	hold := n.heldPayment(t, n.depositWallet(t), time.Hour,
		`status = 'sending', destination_address = '`+moneyShop+`', answered_at = now()`)
	const series = `fiatless_bitcoin_sweep_runs{status="queued"}`
	for _, holdID := range []*uuid.UUID{&hold, nil} {
		testutil.MustExec(t, db, `INSERT INTO bitcoin_sweep_runs (id, blockchain_id, chain_asset_id, treasury_address,
			next_attempt_at, created_by, payment_hold_id) VALUES (gen_random_uuid(), ?, ?, ?, now(), 'gauge-test', ?)`,
			n.blockchainID, n.assetID, moneyShop, holdID)
		if holdID != nil {
			requireNoGauge(t, renderAsRuntime(t, db, nil), series)
		}
	}
	requireGauge(t, renderAsRuntime(t, db, nil), series, 1, 0)
}

// Every open held payment ages, whoever it waits for, a Bitcoin one on its way too: no other gauge names a send that
// hangs there. One answered for good, or whose payment left the chain, does not.
func TestTheHeldPaymentGaugeAgesTheOldestOpenOne(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	series := `fiatless_held_payment_oldest_seconds{network="` + n.code() + `",network_id="` + n.blockchainID.String() + `"}`
	const sent = `, destination_address = '` + moneyShop + `', answered_at = now() - interval `
	n.heldPayment(t, n.depositWallet(t), 90*time.Hour, `status = 'released', answered_at = now() - interval '80 hours'`)
	n.heldPayment(t, n.depositWallet(t), 90*time.Hour, `status = 'returned'`+sent+`'80 hours'`)
	n.heldPayment(t, n.depositWallet(t), 90*time.Hour, `created_at = now() - interval '80 hours', chain_transaction_id = '`+
		n.transaction(t, n.hash(), "reverted", true, 90*time.Hour).String()+`'`)
	requireNoGauge(t, renderAsRuntime(t, db, nil), series)
	for hours, set := range map[int]string{
		25: `created_at = now() - interval '25 hours'`,
		30: `created_at = now() - interval '90 hours', status = 'needs_approval'` + sent + `'30 hours'`,
		40: `created_at = now() - interval '90 hours', status = 'sending'` + sent + `'40 hours'`,
	} {
		hold := n.heldPayment(t, n.depositWallet(t), 90*time.Hour, set)
		requireGauge(t, renderAsRuntime(t, db, nil), series, (time.Duration(hours) * time.Hour).Seconds(), ageSlack)
		testutil.WithTriggersDisabled(t, db, "payment_holds", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `DELETE FROM payment_holds WHERE id = ?`, hold)
		})
	}
}

// The operator's queries of a held payment: what one on its way waits for, and which ones a leaked key named an address
// for that nobody has approved. A neighbour a reorg took holds nothing back.
func TestTheRunbooksReadHeldPayments(t *testing.T) {
	db, n := evmMoneyNetwork(t)
	wallet := n.depositWallet(t)
	const sent = `destination_address = '` + moneyShop + `', answered_at = now(), `
	n.heldPayment(t, wallet, time.Hour, sent+`status = 'sending'`)
	n.heldPayment(t, wallet, time.Hour, `chain_transaction_id = '`+
		n.transaction(t, n.hash(), "reverted", true, time.Hour).String()+`'`)
	waits := func(when string, want int) {
		t.Helper()
		var rows []struct{ Others int }
		if err := db.Raw(runbookSQL(t, "alerts/deposits.md",
			"-- What each held payment on its way to an address waits for")).Scan(&rows).Error; err != nil || len(rows) != 1 ||
			rows[0].Others != want {
			t.Fatalf("%s the runbook answers %+v (%v), want the send and %d other payments", when, rows, err, want)
		}
	}
	waits("beside a payment a reorg took", 0)
	n.heldPayment(t, wallet, time.Hour, `reason = NULL`)
	waits("beside a payment that waits", 1)

	leaked := n.heldPayment(t, wallet, time.Hour, sent+`status = 'needs_approval'`)
	answeredAgain := n.heldPayment(t, wallet, time.Hour, sent+`status = 'needs_approval'`)
	another := n.heldPayment(t, wallet, time.Hour, sent+`status = 'needs_approval'`)
	approved := n.heldPayment(t, wallet, time.Hour, sent+`status = 'sending'`)
	for hold, key := range map[uuid.UUID]string{leaked: "leaked", answeredAgain: "leaked", approved: "leaked", another: "shop"} {
		if err := repositories.RecordOperatorAudit(db, "operator:"+key, "held_payment.send", "held_payment", hold.String(), nil,
			map[string]any{"status": "needs_approval", "destination": moneyShop}); err != nil {
			t.Fatal(err)
		}
	}
	testutil.MustExec(t, db, `UPDATE payment_holds SET destination_address = ? WHERE id = ?`, moneyTreasury, answeredAgain)
	var named []struct {
		ID       uuid.UUID
		Customer string
	}
	if err := db.Raw(strings.ReplaceAll(runbookSQL(t, "incidents/compromise.md",
		"-- What waits for approval to an address this key named"), "<key id>", "leaked")).Scan(&named).Error; err != nil ||
		len(named) != 1 || named[0].ID != leaked || named[0].Customer == "" {
		t.Fatalf("the runbook lists %+v (%v), want the one the leaked key named and nobody answered since", named, err)
	}
}
