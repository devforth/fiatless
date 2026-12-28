package schemarules

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const (
	returnAddress = "0x9999999999999999999999999999999999999999"
	returnOther   = "0x8888888888888888888888888888888888888888"
)

type returnFixture struct {
	testutil.KindFixture
	hold uuid.UUID
}

// A payment of 5 tokens to the kind fixture's customer that waits for the shop.
func seedReturnFixture(t *testing.T) returnFixture {
	t.Helper()
	f := returnFixture{KindFixture: testutil.SeedKindFixture(t)}
	testutil.SeedConfirmationPolicy(t, f.DB, f.Network.BlockchainID, 2)
	f.hold = f.holdOf(t, f.Wallet, "5")
	return f
}

func (f returnFixture) holdOf(t *testing.T, wallet uuid.UUID, amount string) uuid.UUID {
	t.Helper()
	payment, hold := uuid.New(), uuid.New()
	mustExec(t, f.DB, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, state, effective_policy_id, effective_policy_version,
		       required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
		       confirmation_calculated_at, scanner_stale)
		SELECT ?, head.blockchain_id, ?, 'detected', head.policy_id, head.policy_version, 2, 0, 2, 0, clock_timestamp(), false
		  FROM confirmation_policy_heads AS head WHERE head.blockchain_id = ?`, payment,
		"0x"+strings.ReplaceAll(payment.String(), "-", "")+strings.Repeat("0", 32), f.Network.BlockchainID)
	mustExec(t, f.DB, `INSERT INTO payment_holds (id, blockchain_id, chain_transaction_id, deposit_wallet_id, chain_asset_id,
		amount) VALUES (?, ?, ?, ?, ?, ?::numeric)`, hold, f.Network.BlockchainID, payment, wallet, f.Network.TokenAssetID,
		amount)
	return hold
}

func send(db *gorm.DB, hold uuid.UUID, address, usd string) error {
	return db.Exec(`UPDATE payment_holds SET status = 'sending', destination_address = ?, usd_value = ?::numeric, reason = NULL,
		answered_at = clock_timestamp() WHERE id = ?`, address, usd, hold).Error
}

// The console's row of a person sending the hold to an address, ago before now.
func (f returnFixture) approve(t *testing.T, hold uuid.UUID, person, ago string) {
	t.Helper()
	mustExec(t, f.DB, `INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (gen_random_uuid(), 'admin_user', ?, 'admin_console.held_payments.send', 'payment_hold', ?,
		        clock_timestamp() - ?::interval)`, person, hold.String(), ago)
}

// A held payment leaves only by a row that names its accepted answer: that address, tag and coin, from that customer's
// address, at most its amount, once; and what is on its way keeps its answer.
func TestAHeldPaymentLeavesOnlyAsItsAcceptedAnswerSays(t *testing.T) {
	t.Parallel()
	f := seedReturnFixture(t)
	otherWallet, otherAddress := f.NewWallet(t, "return-other")
	testutil.WithPostgresRole(t, f.DB, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		insert := func(kind, columns, values string, args ...any) error {
			row := map[string]any{"network": f.Network.BlockchainID, "kind": kind, "asset": f.Network.TokenAssetID,
				"wallet": f.Wallet, "source": f.Address, "to": returnAddress, "amount": "5", "hold": f.hold, "tag": nil,
				"external": nil}
			for index := 0; index < len(args); index += 2 {
				row[args[index].(string)] = args[index+1]
			}
			return db.Exec(`
				INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
				       max_fee_atomic, amount, destination_type, destination_address, destination_tag, payment_hold_id,
				       fee_policy, status, next_attempt_at, requested_by, external_id`+columns+`)
				VALUES (gen_random_uuid(), @network, @asset, @kind, @wallet, @source,
				       CASE WHEN CAST(@wallet AS uuid) IS NOT NULL THEN 21000000000000 END, CAST(@amount AS numeric), 'address', @to,
				       @tag, @hold, 'normal', 'queued', now(), 'return-test', @external`+values+`)`, row).Error
		}
		refused := func(what string, args ...any) {
			t.Helper()
			testutil.RequireRefusal(t, insert("sweep", "", "", args...), "23514", "return_follows_its_answer", what)
		}
		refused("a hold nobody answered")
		if err := db.Exec(`UPDATE payment_holds SET status = 'needs_approval', destination_address = ?, reason = 'over a limit',
			answered_at = clock_timestamp()`, returnAddress).Error; err != nil {
			t.Fatal(err)
		}
		refused("an answer that waits for a person")
		if err := send(db, f.hold, returnAddress, "5"); err != nil {
			t.Fatal(err)
		}
		refused("another address", "to", returnOther)
		refused("the treasury in the answer's place", "to", f.Treasury)
		refused("a tag the answer does not name", "tag", 7)
		refused("another coin", "asset", f.Network.NativeAssetID)
		refused("another customer's address", "wallet", otherWallet, "source", otherAddress)
		refused("more than the payment", "amount", "5.01")
		testutil.RequireRefusal(t, insert("sweep", "", "", "hold", nil), "23514", "sweep_pays_the_treasury",
			"an address with no hold")
		testutil.RequireRefusal(t, insert("payout", "", "", "wallet", nil, "source", nil, "external", "order-1"), "23514",
			"ck_withdrawals_payment_hold", "a payout from the treasury that names a hold")
		mustExec(t, f.DB, `UPDATE chain_sweep_policies SET enabled = false`)
		if err := insert("sweep", "", "", "amount", "4.9"); err != nil {
			t.Fatal(err)
		}
		change := func(what, constraint, set string, args ...any) {
			t.Helper()
			testutil.RequireRefusal(t, db.Exec(`UPDATE payment_holds SET `+set, args...).Error, "55000", constraint, what)
		}
		for what, set := range map[string]string{
			"another address":  "destination_address = '" + returnOther + "'",
			"another tag":      "destination_tag = 7",
			"another time":     "answered_at = clock_timestamp()",
			"another value":    "usd_value = 0",
			"another approval": "approved_by = 'someone'",
			"a larger amount":  "amount = 6",
		} {
			change(what+" on its way", "payment_hold_keeps_its_answer", set)
		}
		change("an approval asked on its way", "payment_hold_status_moves", "status = 'needs_approval'")
		change("a release on its way", "payment_hold_status_moves",
			"status = 'released', destination_address = NULL, usd_value = NULL")
		testutil.RequireRefusal(t, db.Exec(`UPDATE withdrawals SET payment_hold_id = NULL WHERE payment_hold_id = ?`,
			f.hold).Error, "55000", "", "take the hold off its row")
		if err := db.Exec(`UPDATE payment_holds SET amount = 4.95`).Error; err != nil {
			t.Fatalf("the payment confirmed again with less: %v", err)
		}
		if err := db.Exec(`UPDATE payment_holds SET status = 'returned'`).Error; err != nil {
			t.Fatal(err)
		}
		change("another answer once it arrived", "payment_hold_status_moves", "status = 'waiting', destination_address = NULL")
	})
	// The address's own live-row index stands in front of the hold's: with it gone the second one still falls.
	if err := f.DB.Transaction(func(tx *gorm.DB) error {
		mustExec(t, tx, `DROP INDEX uq_withdrawals_live_sweep_source`)
		mustExec(t, tx, `ALTER TABLE withdrawals DISABLE TRIGGER withdrawals_kind_guard`)
		return tx.Exec(`
			INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
			       max_fee_atomic, amount, destination_type, destination_address, payment_hold_id, fee_policy, status,
			       next_attempt_at, requested_by)
			SELECT gen_random_uuid(), blockchain_id, chain_asset_id, kind, source_wallet_id, source_address, max_fee_atomic,
			       amount, destination_type, destination_address, payment_hold_id, fee_policy, 'queued', now(), requested_by
			  FROM withdrawals WHERE payment_hold_id = ?`, f.hold).Error
	}); err == nil {
		t.Fatal("a second live send of one held payment was written")
	} else {
		testutil.RequireRefusal(t, err, "23505", "uq_withdrawals_live_return", "a second live send")
	}
}

// The payout limits hold an answer that names an address as they hold a payout, and each counts the other. Past them only
// the person the console recorded since the last answer sends it, once, and only where the shop asked.
func TestAnAnswerNamingAnAddressObeysThePayoutLimits(t *testing.T) {
	t.Parallel()
	f := seedReturnFixture(t)
	mustExec(t, f.DB, `UPDATE payout_approval_settings SET mode = 'auto'`)
	counts := func(when, want string) {
		t.Helper()
		var counted string
		if err := f.DB.Raw(`SELECT concat_ws('/', trim_scale(install_day_usd), install_day_payouts,
			trim_scale(new_destinations_24h_usd)) FROM public.payout_limit_window(?)`, returnOther).Row().
			Scan(&counted); err != nil || counted != want {
			t.Fatalf("%s the window counts %s (%v), want %s", when, counted, err, want)
		}
	}
	testutil.WithPostgresRole(t, f.DB, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		over := func(what string, err error) {
			t.Helper()
			testutil.RequireRefusal(t, err, "23514", "payout_within_the_approval_limits", what)
		}
		approved := func(hold uuid.UUID, address, person string) error {
			return db.Exec(`UPDATE payment_holds SET status = 'sending', destination_address = ?, approved_by = ?,
				usd_value = NULL, reason = NULL, answered_at = clock_timestamp() WHERE id = ?`, address, person, hold).Error
		}
		unproven := func(what string, err error) {
			t.Helper()
			testutil.RequireRefusal(t, err, "23514", "payment_hold_approved_in_the_console", what)
		}
		waits := func(what, set string) {
			t.Helper()
			testutil.RequireRefusal(t, db.Exec(`UPDATE payment_holds SET status = 'sending', destination_address = ?, `+set+
				` WHERE id = ?`, returnAddress, f.hold).Error, "23514", "payout_waits_for_approval", what)
		}
		waits("an answer with no price", "answered_at = clock_timestamp()")
		waits("an answer dated into the past", "usd_value = 1, answered_at = now() - interval '25 hours'")
		// 1,000 USD to new addresses in 24 hours.
		over("an answer over the new addresses' limit", send(db, f.hold, returnAddress, "1000.01"))
		if err := send(db, f.hold, returnAddress, "900"); err != nil {
			t.Fatal(err)
		}
		second := f.holdOf(t, f.Wallet, "5")
		over("a second answer that passes it with the first", send(db, second, returnOther, "101"))
		payout := func(usd string) error {
			return db.Exec(`
				INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
				       fee_policy, status, next_attempt_at, requested_by, external_id, usd_value)
				VALUES (gen_random_uuid(), ?, ?, 1, 'address', ?, 'normal', 'queued', now(), 'return-test',
				       gen_random_uuid()::text, ?::numeric)`, f.Network.BlockchainID, f.Network.TokenAssetID, returnOther,
				usd).Error
		}
		over("a payout that passes it with the first", payout("101"))
		if err := payout("60"); err != nil {
			t.Fatal(err)
		}
		over("an answer that passes it with both", send(db, second, returnOther, "41"))

		unproven("a person nobody recorded", approved(second, returnOther, "ann"))
		f.approve(t, second, "bob", "0")
		unproven("another person's approval", approved(second, returnOther, "ann"))
		f.approve(t, f.hold, "ann", "0")
		unproven("an approval of another payment", approved(second, returnOther, "ann"))
		if err := db.Exec(`UPDATE payment_holds SET status = 'needs_approval', destination_address = ?, reason = 'over',
			answered_at = clock_timestamp() WHERE id = ?`, returnOther, second).Error; err != nil {
			t.Fatal(err)
		}
		unproven("an approval older than the shop's answer", approved(second, returnOther, "bob"))
		counts("beside an answer that waits for a person", "960/2/960")
		f.approve(t, second, "ann", "0")
		unproven("an address the shop did not ask for", approved(second, returnAddress, "ann"))
		if err := approved(second, returnOther, "ann"); err != nil {
			t.Fatal(err)
		}
		counts("beside an answer a person let through", "960/2/960")
		// Its send failed: the same approval sends it nowhere else.
		if err := db.Exec(`UPDATE payment_holds SET status = 'waiting', destination_address = NULL, approved_by = NULL,
			reason = 'node_refuses_the_transfer' WHERE id = ?`, second).Error; err != nil {
			t.Fatal(err)
		}
		unproven("one approval used twice", approved(second, returnOther, "ann"))
	})
	// One that waits again sent nothing and leaves the budget.
	mustExec(t, f.DB, `UPDATE payment_holds SET status = 'waiting', destination_address = NULL, usd_value = NULL
		WHERE id = ?`, f.hold)
	counts("after the first asks again", "60/1/60")
}

// Each change of a hold's status is told once, in the change's transaction, as the api shows it; another change of the
// row is told not at all.
func TestAHeldPaymentsStatusIsToldOnceAChange(t *testing.T) {
	t.Parallel()
	f := seedReturnFixture(t)
	told := func() []string {
		t.Helper()
		var events []string
		if err := f.DB.Raw(`
			SELECT concat_ws(' ', payload->>'status', payload->'destination'->>'address', payload->>'reason')
			  FROM outbox_events WHERE event_type = 'held_payment.updated' AND aggregate_type = 'chain_transaction'
			   AND jsonb_typeof(payload->'amount_sent') = 'null' AND jsonb_typeof(payload->'tx_hash') = 'null' AND payload->>'held_payment_id' = ?::text
			   AND payload->>'transaction_id' = aggregate_id AND payload->>'wallet_id' = ?::text
			 ORDER BY occurred_at`, f.hold, f.Wallet).Scan(&events).Error; err != nil {
			t.Fatal(err)
		}
		return events
	}
	mustExec(t, f.DB, `UPDATE payment_holds SET amount = 6`)
	if events := told(); len(events) != 0 {
		t.Fatalf("a hold that opened and changed its amount told %q", events)
	}
	testutil.WithPostgresRole(t, f.DB, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		for _, address := range []string{returnAddress, returnOther} {
			if err := send(db, f.hold, address, "5"); err != nil {
				t.Fatal(err)
			}
			if err := db.Exec(`UPDATE payment_holds SET status = 'waiting', destination_address = NULL, usd_value = NULL,
				reason = 'token_refused'`).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Exec(`UPDATE payment_holds SET status = 'released', reason = NULL, answered_at = clock_timestamp()`).
			Error; err != nil {
			t.Fatal(err)
		}
	})
	if got, want := strings.Join(told(), "|"), "sending "+returnAddress+"|waiting token_refused|sending "+
		returnOther+"|waiting token_refused|released"; got != want {
		t.Fatalf("the shop was told %q, want %q", got, want)
	}
}
