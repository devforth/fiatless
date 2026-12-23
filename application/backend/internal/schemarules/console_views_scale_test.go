package schemarules

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The template literal export const name holds in the console's source file.
func consoleSQL(t *testing.T, file, name string) string {
	t.Helper()
	source, err := os.ReadFile("../../../frontend/admin-app/src/" + file)
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile("(?s)export const " + name + " = `(.*?)`;").FindSubmatch(source)
	if found == nil {
		t.Fatalf("%s holds no %s", file, name)
	}
	return string(found[1])
}

// Every table and index as if never analyzed (PostgreSQL 18).
const clearStatistics = `
	DO $$
	DECLARE
	    relation record;
	BEGIN
	    FOR relation IN
	        SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	         WHERE n.nspname = 'public' AND c.relkind IN ('r', 'i')
	    LOOP
	        PERFORM pg_clear_relation_stats('public', relation.relname);
	    END LOOP;
	    FOR relation IN
	        SELECT c.relname, a.attname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	          JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
	         WHERE n.nspname = 'public' AND c.relkind = 'r'
	    LOOP
	        PERFORM pg_clear_attribute_stats('public', relation.relname, relation.attname, false);
	    END LOOP;
	END $$`

// Twenty settled and twenty pending airdrops of 10,000 transfers to the same 10,000 customers, beside a 1,000,000-
// transfer history of the asset at a stranger's address: every console list and count over the payment, movement and
// balance views, and the merchant API's transaction lists, answer inside their waits (the console's 60 s, 1 s for a
// payment or a customer's; a merchant API page 100 µs per customer it can name) on statistics from before the airdrops,
// on none but one table's, on none and on fresh ones. Pending airdrops carry the verdicts their batch kept, so no
// payments read reads an effect.
func TestTheConsoleAndTheMerchantAPIListTwentyAirdropsInsideTheirWaits(t *testing.T) {
	testutil.Budget(t)
	// 2.2 million rows: a server of its own on disk, never a server's memory.
	testutil.StartOwnDiskPostgres(t)
	const customers, airdrops, history = 10000, 20, 1000000
	f, payment, pending, deposit := seedAirdrops(t, customers, airdrops, airdrops, history)

	// Judging one more payment reads a wallet per address it asks about: estimated as hundreds of assets, the planner
	// hashed every wallet of the install once per payment.
	small := f.transfer(t, f.walletAddress, "1", airdropStranger)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		before := testutil.RowsRead(t, tx, "wallets")
		if err := tx.Exec(sqlfrag.JudgeOwnSpends("payment.id = ?"), small.transactionID).Error; err != nil {
			return err
		}
		if read := testutil.RowsRead(t, tx, "wallets") - before; read > 10 {
			t.Fatalf("judging a one-transfer payment read %d wallets, want a few", read)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Autovacuum's first analyze after a clear takes one table: the movements' or the requests' timed out 143's join.
	// Fresh statistics come vacuumed, as autovacuum leaves them: unvacuumed, the planner's range probes read rows.
	for _, state := range []struct{ label, sql, analyze string }{
		{"statistics from before the airdrops", "", ""},
		{"no statistics but the movements'", clearStatistics, "wallet_movements"},
		{"no statistics but the requested assets'", clearStatistics, "deposit_wallet_requested_assets"},
		{"no statistics", clearStatistics, ""}, {"fresh statistics", "VACUUM ANALYZE", ""},
	} {
		if state.sql != "" {
			mustExec(t, f.db, state.sql)
		}
		if state.analyze != "" {
			mustExec(t, f.db, `ANALYZE `+state.analyze)
		}
		listsInsideTheirWaits(t, f, state.label, payment, pending, deposit, customers, airdrops, airdrops, false)
		if t.Failed() {
			// Each further state would wait out every cut read again.
			t.FailNow()
		}
	}
}

const airdropStranger = "TConsoleScaleStranger0000000000001"

// Airdrops settled and pending, of a transfer to each of the same customers, and the asset's history at the stranger's
// address, on statistics analyzed with the customers only; each pending one's verdicts kept as its batch keeps them.
// Returns the first airdrop, the first pending one and the first customer.
func seedAirdrops(t *testing.T, customers, airdrops, pendingAirdrops, history int) (*paymentFixture, uuid.UUID, uuid.UUID,
	uuid.UUID) {
	t.Helper()
	const stranger = airdropStranger
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TConsoleScaleTreasury0000000000001", "TConsoleScaleDeposit00000000000001")
	var meta uuid.UUID
	if err := f.db.Raw(`SELECT meta_id FROM wallets WHERE id = ?`, f.walletID).Row().Scan(&meta); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `
		WITH made AS (
		    INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		    SELECT gen_random_uuid(), 'TConsoleScaleCustomer' || lpad(n::text, 13, '0'), ?, 1000 + n,
		           'm/44h/195h/0h/0/' || (1000 + n)
		      FROM generate_series(1, ?) AS n
		    RETURNING id, address)
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		    actual_address_type, address, status, requested_by)
		SELECT made.id, ?, made.id, 'many-' || made.address, 'default', made.address, 'active',
		       'console scale test'
		  FROM made`, meta, customers, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id)
		SELECT deposit.id, asset.blockchain_id, asset.id
		  FROM deposit_wallets AS deposit JOIN chain_assets AS asset ON asset.id = ?
		 WHERE deposit.external_id LIKE 'many-%'`, f.assetID)
	// Statistics from before the airdrops: the customers analyzed, nothing written since.
	mustExec(t, f.db, `ANALYZE`)
	var payment, pending uuid.UUID
	for index := range airdrops + pendingAirdrops {
		settled := index < airdrops
		state := map[bool]string{true: "confirmed", false: "detected"}[settled]
		seeded := f.effect(t, state, "canonical", map[bool]string{true: "confirmed", false: "provisional"}[settled],
			"balance_delta", stranger, "-1")
		switch index {
		case 0:
			payment = seeded.transactionID
		case airdrops:
			pending = seeded.transactionID
		}
		mustExec(t, f.db, `UPDATE chain_transactions SET sender_address = ? WHERE id = ?`, stranger,
			seeded.transactionID)
		mustExec(t, f.db, `INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
		                    VALUES (?, ?, 'deposit')`, seeded.transactionID, f.blockchainID)
		// An event per transfer, the stranger's debit and the customer's credit named on its wallet.
		mustExec(t, f.db, `
			WITH transfer AS MATERIALIZED (
			    SELECT gen_random_uuid() AS event_id, deposit.wallet_id, deposit.address, n
			      FROM deposit_wallets AS deposit, LATERAL (SELECT row_number() OVER () AS n) AS numbered
			     WHERE deposit.external_id LIKE 'many-%'
			), events AS (
			    INSERT INTO chain_events (id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind, source,
			        status, finality, allowlist_revision, event_time)
			    SELECT transfer.event_id, source.blockchain_id, source.chain_transaction_id,
			           source.event_key || ':' || transfer.address, source.tx_id, source.event_kind, source.source,
			           source.status, source.finality, source.allowlist_revision, source.event_time
			      FROM transfer, chain_events AS source WHERE source.id = ?
			    RETURNING id)
			INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id,
			    address, amount, raw_amount, kind)
			SELECT gen_random_uuid(), ?, transfer.event_id, transfer.event_id::text || ':' || side.index, side.index, ?,
			       CASE WHEN side.index = 1 THEN transfer.wallet_id END,
			       CASE WHEN side.index = 1 THEN transfer.address ELSE ? END, side.amount, side.amount::text,
			       'balance_delta'
			  FROM transfer CROSS JOIN (VALUES (0, -1), (1, 1)) AS side (index, amount)
			 WHERE (SELECT count(*) FROM events) > 0`, seeded.eventID, f.blockchainID, f.assetID, stranger)
		if settled {
			// As the confirmation worker stores it when the payment confirms.
			mustExec(t, f.db, sqlfrag.JudgeOwnSpends("payment.id = ?"), seeded.transactionID)
		} else {
			mustExec(t, f.db, sqlfrag.KeepPendingOwnSpends, "{"+seeded.transactionID.String()+"}")
		}
	}
	// The asset's history at the stranger's address, a transfer per event, ten to a confirmed transaction: one event of
	// a million transfers hid every plan that reads the network's events or transactions.
	historic := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", stranger, "1")
	// In one session, its plans discarded first: a foreign-key check planned while a table was tiny scans the whole
	// table once per row after it grows, and nothing replans it while autovacuum is off.
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		for _, statement := range []struct {
			sql  string
			args []any
		}{
			{`DISCARD PLANS`, nil},
			{`INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_position, state, effective_policy_id,
			      effective_policy_version, required_confirmation_count, current_confirmation_count,
			      remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			      confirmation_calculated_at, scanner_stale, sender_address)
			  SELECT gen_random_uuid(), blockchain_id, 'history:' || n, inclusion_position, state, effective_policy_id,
			         effective_policy_version, required_confirmation_count, current_confirmation_count,
			         remaining_confirmation_count, progress_percent, required_position, now(), now(), false, ?
			    FROM chain_transactions, generate_series(1, ?) AS n WHERE id = ?`,
				[]any{stranger, history / 10, historic.transactionID}},
			{`DISCARD PLANS`, nil},
			{`INSERT INTO chain_events (id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind, source,
			      status, finality, allowlist_revision, event_time)
			  SELECT gen_random_uuid(), source.blockchain_id, payment.id, payment.tx_hash || ':' || n, payment.tx_hash,
			         source.event_kind, source.source, source.status, source.finality, source.allowlist_revision,
			         source.event_time
			    FROM chain_transactions AS payment, generate_series(1, 10) AS n, chain_events AS source
			   WHERE payment.blockchain_id = ? AND payment.tx_hash LIKE 'history:%' AND source.id = ?`,
				[]any{f.blockchainID, historic.eventID}},
			{`DISCARD PLANS`, nil},
			{`INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
			      amount, raw_amount, kind)
			  SELECT gen_random_uuid(), blockchain_id, id, 'history', 0, ?, ?, 1, '1', 'balance_delta'
			    FROM chain_events WHERE blockchain_id = ? AND event_key LIKE 'history:%'`,
				[]any{f.assetID, stranger, f.blockchainID}},
		} {
			if err := tx.Exec(statement.sql, statement.args...).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("write the history: %v", err)
	}
	var deposit uuid.UUID
	if err := f.db.Raw(`SELECT id FROM deposit_wallets WHERE external_id LIKE 'many-%' ORDER BY external_id LIMIT 1`).
		Row().Scan(&deposit); err != nil {
		t.Fatal(err)
	}
	return f, payment, pending, deposit
}

// A console read: the SQL the console sends, its arguments, and the rows it must return (-1: any).
type consoleRead struct {
	name string
	sql  string
	args []any
	rows int
}

// Every console list and count over the payment, movement and balance views, as the console's role, and the merchant
// API's transaction lists, inside their waits; no console read reads the asset's history at the stranger's address,
// and no payments read reads an effect. paymentsOnly: the payments reads alone.
func listsInsideTheirWaits(
	t *testing.T, f *paymentFixture, label string, payment, pendingPayment, deposit uuid.UUID,
	customers, settledAirdrops, pendingAirdrops int, paymentsOnly bool,
) {
	t.Helper()
	settled, pending := customers*settledAirdrops, customers*pendingAirdrops
	var wallet uuid.UUID
	if err := f.db.Raw(`SELECT wallet_id FROM deposit_wallets WHERE id = ?`, deposit).Row().Scan(&wallet); err != nil {
		t.Fatal(err)
	}
	network, row := f.blockchainID, wallet.String()+":"+f.assetID.String()+":"+payment.String()
	pendingRow := wallet.String() + ":" + f.assetID.String() + ":" + pendingPayment.String()
	// One airdrop's transfers: what a read of one transaction may read.
	airdrop := int64(customers)
	// For each read by key, the most effects and kept movements it may read: what its key names, never the network's
	// movements or history.
	bounds := map[string][2]int64{
		"a payment": {0, 1}, "a pending payment": {0, 2 * airdrop},
		"a transaction's movements count": {0, 2 * airdrop}, "a transaction's movements": {0, 2 * airdrop},
		"a movement": {0, 1}, "a treasury incident's symbol": {0, 1},
	}
	paymentColumns := `"id", "event_time", "customer", "amount", "symbol", "blockchain_id", "state", "sender_address",
		"deposit_address", "tx_hash", "current_confirmation_count", "required_confirmation_count",
		"remaining_confirmation_count", "progress_percent", "scanner_stale", "block_position", "confirmed_at",
		"deposit_wallet_id", "chain_asset_id", "chain_transaction_id"`
	movementColumns := `"id", "event_time", "blockchain_id", "wallet_amount", "symbol", "tx_hash", "state",
		"scanner_stale", "current_confirmation_count", "required_confirmation_count", "sender_address",
		"recipient_address", "fee", "confirmed_at", "block_position", "wallet_id", "chain_asset_id", "chain_transaction_id"`
	reads := []consoleRead{
		{"payments count", `SELECT COUNT(*) FROM "customer_payments" WHERE "blockchain_id" IN (?)`, []any{network}, 1},
		{"payments page", `SELECT ` + paymentColumns + ` FROM "customer_payments" WHERE "blockchain_id" IN (?)
			ORDER BY "event_time" desc LIMIT 20 OFFSET 0`, []any{network}, 20},
		{"payments last page", `SELECT ` + paymentColumns + ` FROM "customer_payments" WHERE "blockchain_id" IN (?)
			ORDER BY "event_time" desc LIMIT 20 OFFSET ?`, []any{network, settled + pending - 20}, 20},
		{"payments of customers", `SELECT COUNT(*) FROM "customer_payments" WHERE "customer" ILIKE ?
			AND "blockchain_id" IN (?)`, []any{"%many-%", network}, 1},
		{"a customer's payments count", `SELECT COUNT(*) FROM "customer_payments" WHERE "deposit_wallet_id" = ?
			AND "blockchain_id" IN (?)`, []any{deposit, network}, 1},
		{"a customer's payments", `SELECT ` + paymentColumns + ` FROM "customer_payments"
			WHERE "deposit_wallet_id" = ? AND "blockchain_id" IN (?) ORDER BY "event_time" desc LIMIT 20 OFFSET 0`,
			[]any{deposit, network}, 20},
		{"a payment", `SELECT ` + paymentColumns + ` FROM "customer_payments" WHERE "id" = ? AND "blockchain_id" IN (?)
			AND "chain_asset_id" = ? AND "chain_transaction_id" = ? LIMIT 1 OFFSET 0`,
			[]any{row, network, f.assetID, payment}, 1},
		{"a pending payment", `SELECT ` + paymentColumns + ` FROM "customer_payments" WHERE "id" = ?
			AND "blockchain_id" IN (?) AND "chain_asset_id" = ? AND "chain_transaction_id" = ? LIMIT 1 OFFSET 0`,
			[]any{pendingRow, network, f.assetID, pendingPayment}, 1},
		{"pending payments count", `SELECT COUNT(*) FROM "customer_payments" WHERE "state" IN ('detected', 'confirming')
			AND "blockchain_id" IN (?)`, []any{network}, 1},
		{"payments by asset", `SELECT COUNT(*) FROM "customer_payments" WHERE "symbol" ILIKE ? AND "blockchain_id" IN (?)`,
			[]any{"%BVC%", network}, 1},
		{"payments in a time range", `SELECT ` + paymentColumns + ` FROM "customer_payments"
			WHERE "event_time" >= ? AND "event_time" <= ? AND "blockchain_id" IN (?) ORDER BY "event_time" desc
			LIMIT 20 OFFSET 0`, []any{"2000-01-01T00:00:00Z", "2100-01-01T00:00:00Z", network}, 20},
		{"the assistant's arriving", consoleSQL(t, "api/overview.ts", "ARRIVING_SQL"), nil, 1},
		{"an asset's payments count", `SELECT COUNT(*) FROM "customer_payments" WHERE "chain_asset_id" = ?
			AND "blockchain_id" IN (?)`, []any{f.assetID, network}, 1},
		{"movements count", `SELECT COUNT(*) FROM "wallet_transactions" WHERE "blockchain_id" IN (?)`, []any{network}, 1},
		{"movements page", `SELECT ` + movementColumns + ` FROM "wallet_transactions" WHERE "blockchain_id" IN (?)
			ORDER BY "event_time" desc LIMIT 20 OFFSET 0`, []any{network}, 20},
		{"a wallet's movements count", `SELECT COUNT(*) FROM "wallet_transactions" WHERE "wallet_id" = ?
			AND "blockchain_id" IN (?)`, []any{wallet, network}, 1},
		{"a wallet's movements", `SELECT ` + movementColumns + ` FROM "wallet_transactions" WHERE "wallet_id" = ?
			AND "blockchain_id" IN (?) ORDER BY "event_time" desc LIMIT 20 OFFSET 0`, []any{wallet, network}, 20},
		{"the treasury's movements count", `SELECT COUNT(*) FROM "wallet_transactions" WHERE "wallet_id" = ?
			AND "blockchain_id" IN (?)`, []any{f.walletID, network}, 1},
		{"a transaction's movements count", `SELECT COUNT(*) FROM "wallet_transactions"
			WHERE "chain_transaction_id" = ? AND "blockchain_id" IN (?)`, []any{payment, network}, 1},
		{"a transaction's movements", `SELECT ` + movementColumns + ` FROM "wallet_transactions"
			WHERE "chain_transaction_id" = ? AND "blockchain_id" IN (?) ORDER BY "event_time" desc LIMIT 20 OFFSET 0`,
			[]any{payment, network}, 20},
		{"a movement", `SELECT ` + movementColumns + ` FROM "wallet_transactions" WHERE "id" = ?
			AND "blockchain_id" IN (?) LIMIT 1 OFFSET 0`, []any{row, network}, 1},
		{"movements by hash", `SELECT COUNT(*) FROM "wallet_transactions" WHERE "tx_hash" ILIKE ?
			AND "blockchain_id" IN (?)`, []any{"%aaa%", network}, 1},
		{"movements by state", `SELECT COUNT(*) FROM "wallet_transactions" WHERE "state" IN (?)
			AND "blockchain_id" IN (?)`, []any{"confirmed", network}, 1},
		{"movements by asset", `SELECT ` + movementColumns + ` FROM "wallet_transactions" WHERE "symbol" ILIKE ?
			AND "blockchain_id" IN (?) ORDER BY "event_time" desc LIMIT 20 OFFSET 0`, []any{"%BVC%", network}, 20},
		{"an asset's movements count", `SELECT COUNT(*) FROM "wallet_transactions" WHERE "chain_asset_id" = ?
			AND "blockchain_id" IN (?)`, []any{f.assetID, network}, 1},
		{"a treasury incident's symbol", `SELECT movement.symbol FROM public.wallet_transactions AS movement
			WHERE movement.wallet_id = ? AND movement.chain_asset_id = ? AND movement.chain_transaction_id = ? LIMIT 1`,
			[]any{wallet, f.assetID, payment}, 1},
		{"Home's treasury", consoleSQL(t, "api/overview.ts", "TREASURY_SQL"), nil, -1},
		{"a wallet's balances", `SELECT chain_asset_id, confirmed_amount::text, pending_amount::text,
			transaction_count::text, last_activity_at FROM public.wallet_asset_balances WHERE wallet_id = ?
			ORDER BY (standard <> 'native'), confirmed_amount DESC, symbol`, []any{wallet}, 1},
		walletsListConsoleRead(t, "wallets found by asset", "wallets balances address shown count", 1,
			network, "%none%", true),
		walletsListConsoleRead(t, "wallets by activity", "wallets balances address hidden rows by activity DESC", 25,
			network, nil, false, 25, 0),
		{"a page's balances", `SELECT wallet_id, chain_asset_id, confirmed_amount::text FROM public.wallet_asset_balances
			WHERE wallet_id = ANY (ARRAY(SELECT id FROM public.wallets ORDER BY address LIMIT 25))
			ORDER BY (standard <> 'native'), symbol`, nil, -1},
		{"the network's balances", `SELECT count(*), sum(confirmed_amount)::text FROM public.wallet_asset_balances
			WHERE blockchain_id = ?`, []any{network}, 1},
	}
	// The shell's reads: the sidebar badges run on every page load, Latest on every Home refresh, the deposit toasts'
	// read on each balance change in every tab. Array parameters go as one literal, as node-postgres sends them.
	networks, codes := "{"+network.String()+"}", "{"+strings.Join(consoleStrings(t, "api/overview.ts", "TREASURY_FUNDS_CODES"), ",")+"}"
	for _, read := range []struct {
		name, file, constant string
		args                 []any
		rows                 int
	}{
		{"the Cases badge's nonce cases", "menuBadges.ts", "NONCE_CASES_SQL", nil, 1},
		{"the Cases badge's open incidents", "menuBadges.ts", "OPEN_INCIDENTS_COUNT_SQL", nil, 1},
		{"the Cases badge's open deposit gaps", "menuBadges.ts", "OPEN_DEPOSIT_GAPS_SQL", nil, 1},
		{"the Cases badge's undecided arrivals", "menuBadges.ts", "OPEN_ARRIVALS_SQL", nil, 1},
		{"the Payouts badge's failed payouts", "menuBadges.ts", "FAILED_PAYOUTS_SQL", nil, 1},
		{"the Payouts badge's waiting queue", "api/overview.ts", "QUEUED_SQL", []any{codes}, -1},
		{"the Networks badge", "menuBadges.ts", "NETWORKS_BEHIND_SQL", []any{false}, 1},
		{"Home's latest networks", "api/overview.ts", "LATEST_NETWORKS_SQL", []any{false}, -1},
		{"Home's latest payments", "api/overview.ts", "LATEST_PAYMENTS_SQL", []any{networks}, 6},
		{"Home's latest payouts", "api/overview.ts", "LATEST_PAYOUTS_SQL", []any{networks}, -1},
		{"Home's latest treasury", "api/overview.ts", "LATEST_TREASURY_SQL", []any{networks}, -1},
		{"the deposit toasts' arrivals", "api/receive.ts", "RECEIVE_ARRIVALS_SQL", nil, -1},
		{"payout symbols", "resources/withdrawals.ts", "SYMBOL_SQL", []any{"{" + f.assetID.String() + "}"}, 1},
		// The charts' marks: a window holding every airdrop.
		{"Home's treasury movements per day", "api/holdings.ts", "TREASURY_COUNTS_SQL",
			[]any{"2000-01-01", "2100-01-01"}, -1},
		{"a customer's payments per day", "api/customerAssets.ts", "RECEIVED_SQL",
			[]any{deposit, "2000-01-01T00:00:00Z"}, -1},
	} {
		reads = append(reads, consoleRead{read.name, gormPlaceholders(consoleSQL(t, read.file, read.constant)), read.args, read.rows})
	}
	// The S lists' shapes, on the oldest statistics and the freshest.
	if label == "statistics from before the airdrops" || label == "fresh statistics" {
		reads = append(reads, ledgerListReads(f, network, deposit, wallet, paymentColumns, movementColumns)...)
	}
	if paymentsOnly {
		reads = slices.DeleteFunc(reads, func(read consoleRead) bool { return !strings.Contains(read.sql, "customer_payments") })
	}
	// Read by key, a payment's or a customer's, so a pending payment's verdicts are read by key too.
	byKey := map[string]bool{"a payment": true, "a pending payment": true, "a customer's payments": true,
		"a customer's payments count": true, "a customer's newest S payments": true,
		"a customer's S payments, all of them": true, "a customer's S payments, all of them, counted": true}
	console, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresAdminRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if plain, err := console.DB(); err == nil {
			_ = plain.Close()
		}
	}()
	for _, read := range reads {
		var effects, movements, entries int64
		var took time.Duration
		started := time.Now()
		count := 0
		err := console.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`SET LOCAL statement_timeout = '60s'`).Error; err != nil {
				return err
			}
			// As the console's sessions run (admin-app src/runtimeAdmission.ts withoutJit).
			if err := tx.Exec(`SET LOCAL jit = off`).Error; err != nil {
				return err
			}
			var plan string
			if err := tx.Raw("EXPLAIN (FORMAT JSON) "+read.sql, read.args...).Row().Scan(&plan); err != nil {
				return err
			}
			if wide := wholeAssetReads(t, plan); wide != "" {
				t.Errorf("%s: %s reads the asset's effects %s, its whole history:\n%s", label, read.name, wide, plan)
			}
			before, movementsBefore := testutil.RowsRead(t, tx, "chain_effects"), tableReads(t, tx, "wallet_movements")
			entriesBefore := testutil.RowsRead(t, tx, "wallet_movements")
			rows, err := tx.Raw(read.sql, read.args...).Rows()
			if err != nil {
				return err
			}
			for rows.Next() {
				count++
			}
			if err := rows.Close(); err != nil {
				return err
			}
			effects = testutil.RowsRead(t, tx, "chain_effects") - before
			entries = testutil.RowsRead(t, tx, "wallet_movements") - entriesBefore
			movements = tableReads(t, tx, "wallet_movements") - movementsBefore
			return nil
		})
		took = time.Since(started)
		t.Logf("%s: %s took %s, %d rows, reading %d effects and %d movements (%d with their index entries)", label,
			read.name, took.Round(time.Millisecond), count, effects, movements, entries)
		switch {
		case err != nil:
			t.Errorf("%s: %s: %v", label, read.name, err)
		case read.rows >= 0 && count != read.rows:
			t.Errorf("%s: %s returned %d rows, want %d", label, read.name, count, read.rows)
		case bounds[read.name] != [2]int64{} && (effects > bounds[read.name][0] || movements > bounds[read.name][1]):
			t.Errorf("%s: %s read %d effects and %d movements, past the %d and %d its key names", label, read.name,
				effects, movements, bounds[read.name][0], bounds[read.name][1])
		// On older statistics the planner may AND a key's entries with the network's every entry.
		case bounds[read.name] != [2]int64{} && label == "fresh statistics" && entries > 4*bounds[read.name][1]:
			t.Errorf("%s: %s read %d movements and index entries, past four for each of the %d its key names", label,
				read.name, entries, bounds[read.name][1])
		case strings.Contains(read.sql, "customer_payments") && effects != 0:
			t.Errorf("%s: %s read %d effects, want none: every payment's verdict is kept", label, read.name, effects)
		case byKey[read.name] && took > time.Second:
			t.Errorf("%s: %s took %s, past the 1 s of a read by key", label, read.name, took.Round(time.Millisecond))
		}
	}
	if paymentsOnly {
		return
	}

	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)),
		&gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if plain, err := runtime.DB(); err == nil {
			_ = plain.Close()
		}
	}()
	// Pages of 20 airdrops, 200,000 customers named, read as the handler reads them: one more than the page. A page
	// reads its own transfers, a pending one's twice (its verdict is asked), never the asset's history or the network's
	// events. The API states no wait and names every customer each transaction paid, so a page gets 100 µs per name it
	// can hold, 21 s (one transaction of 10,000 names took 10 s): 3.6-6 s alone, 10 s beside a loaded suite.
	const page = 20
	transactions := settledAirdrops + pendingAirdrops
	wait := time.Duration((page+1)*airdrop) * 100 * time.Microsecond
	for _, list := range []struct {
		name  string
		query repositories.TransactionListQuery
	}{
		{"the network's", repositories.TransactionListQuery{NetworkID: &network, Limit: page + 1}},
		{"a customer's", repositories.TransactionListQuery{WalletID: &deposit, Limit: page + 1}},
		{"the asset's", repositories.TransactionListQuery{NetworkID: &network, AssetID: &f.assetID, Limit: page + 1}},
	} {
		listed, slowest, widest, eventsRead, entries := 0, time.Duration(0), int64(0), int64(0), int64(0)
		for query := list.query; ; {
			var records []repositories.ExternalTransactionRecord
			started := time.Now()
			err := runtime.Transaction(func(tx *gorm.DB) error {
				ctx, cancel := context.WithTimeout(context.Background(), wait)
				defer cancel()
				store, err := repositories.NewSQLExternalAPIStore(tx, []uuid.UUID{network}, nil, nil)
				if err != nil {
					return err
				}
				before, eventsBefore := tableReads(t, tx, "chain_effects"), tableReads(t, tx, "chain_events")
				entriesBefore := testutil.RowsRead(t, tx, "chain_effects", "chain_events")
				if records, err = store.ListTransactions(ctx, query); err != nil {
					return err
				}
				entries = max(entries, testutil.RowsRead(t, tx, "chain_effects", "chain_events")-entriesBefore)
				widest = max(widest, tableReads(t, tx, "chain_effects")-before)
				eventsRead = max(eventsRead, tableReads(t, tx, "chain_events")-eventsBefore)
				return nil
			})
			slowest = max(slowest, time.Since(started))
			if err != nil {
				t.Errorf("%s: the merchant API's list of %s transactions after %d: %v; want each page inside %s", label,
					list.name, listed, err, wait)
				break
			}
			if len(records) <= page {
				listed += len(records)
				break
			}
			listed += page
			query.Cursor = &repositories.PageCursor{CreatedAt: records[page-1].CreatedAt, ID: records[page-1].ID}
		}
		t.Logf("%s: the merchant API listed %s %d transactions, the slowest page in %s, the widest reading %d effects "+
			"and %d events (%d with their index entries)", label, list.name, listed, slowest.Round(time.Millisecond),
			widest, eventsRead, entries)
		if listed != transactions {
			t.Errorf("%s: the merchant API listed %s %d transactions, want %d", label, list.name, listed, transactions)
		}
		// Measured 2 per own transfer (820,861 effects, 410,861 events); the asset's history adds 1,000,000 of each.
		if effects, events := 3*(page+1)*2*airdrop, 3*(page+1)*airdrop; widest > effects || eventsRead > events {
			t.Errorf("%s: a page of %s transactions read %d effects and %d events, past the %d and %d of its own "+
				"transfers", label, list.name, widest, eventsRead, effects, events)
		}
		// Each row with its index entry, on fresh statistics two more entries by index alone, and for the asset's list
		// each transaction's event entries once (4,120,408); the asset's history by an index alone adds 1,000,000.
		if most := (7*3*(page+1) + int64(transactions)) * airdrop; entries > most {
			t.Errorf("%s: a page of %s transactions read %d effects, events and index entries, past the %d of its own "+
				"transfers", label, list.name, entries, most)
		}
	}
}

// How the plan reads chain_effects other than by address or by event ("" when it never does): a scan of the table,
// or idx_chain_effects_asset_address by the asset alone, reads the asset's whole history.
func wholeAssetReads(t *testing.T, plan string) string {
	t.Helper()
	var nodes []map[string]any
	if err := json.Unmarshal([]byte(plan), &nodes); err != nil || len(nodes) != 1 {
		t.Fatalf("decode the plan: %v\n%s", err, plan)
	}
	found := ""
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		condition, _ := node["Index Cond"].(string)
		switch {
		case node["Relation Name"] == "chain_effects" && strings.HasPrefix(fmt.Sprint(node["Node Type"]), "Seq Scan"):
			found = "by a scan of the table"
		case node["Index Name"] == "idx_chain_effects_asset_address" && !strings.Contains(condition, "address = "):
			found = "by " + condition
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			walk(child.(map[string]any))
		}
	}
	walk(nodes[0]["Plan"].(map[string]any))
	return found
}

// The table's rows alone the transaction has read so far: testutil.RowsRead counts the index entries beside them.
func tableReads(t *testing.T, tx *gorm.DB, table string) int64 {
	t.Helper()
	var reads int64
	if err := tx.Raw(`
		SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) FROM pg_stat_xact_user_tables
		 WHERE relname = ?`, table).Row().Scan(&reads); err != nil {
		t.Fatalf("count the transaction's reads: %v", err)
	}
	return reads
}

// A statement of the Wallets list (api/wallets.sql.json) as a console read.
func walletsListConsoleRead(t *testing.T, name, statement string, rows int, args ...any) consoleRead {
	t.Helper()
	sql, bound := positional(walletsListStatements(t)[statement], args...)
	return consoleRead{name, sql, bound, rows}
}
