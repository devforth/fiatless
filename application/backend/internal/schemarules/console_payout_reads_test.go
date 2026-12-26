package schemarules

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A withdrawal of kind as its lane left it, created createdAgo, its lifecycle's own guards aside: a payout pays an
// outsider, a sweep leaves the customer's address for the treasury, a gas top-up goes the other way. A queued one waits
// on lastError when set; a failed or confirmed one finished now.
func (f *paymentFixture) withdrawalOf(
	t *testing.T, kind, status string, createdAgo time.Duration, lastError string,
) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var wallet *uuid.UUID
	var source, maxFee, reference *string
	destination := "TConsolePayoutReadsPayee000000001"
	switch kind {
	case "payout":
		reference = new("reads-" + id.String())
	case "sweep":
		wallet, source, maxFee, destination = &f.depositID, &f.depositAddress, new("1"), f.walletAddress
	case "gas_top_up":
		destination = f.depositAddress
	}
	var landed *uuid.UUID
	if status == "confirmed" {
		landed = new(f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", destination, "1").transactionID)
	}
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `
			WITH stamp AS (SELECT now() - make_interval(secs => ?) AS created)
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
				max_fee_atomic, external_id, amount, destination_type, destination_address, fee_policy,
				status, next_attempt_at, last_error, last_error_at, chain_transaction_id, tx_hash, broadcast_at,
				failure_code, failure_message, completed_at, requested_by, created_at, updated_at)
			SELECT ?, ?, ?, ?, ?, ?, ?::numeric, ?, 1, 'address', ?, 'normal', ?,
			       CASE WHEN ? = 'queued' THEN stamp.created END, NULLIF(?, ''),
			       CASE WHEN ? <> '' THEN stamp.created END,
			       landed.id, landed.tx_hash, CASE WHEN landed.id IS NOT NULL THEN stamp.created END,
			       CASE WHEN ? = 'failed' THEN 'console_reads_test' END,
			       CASE WHEN ? = 'failed' THEN 'console payout reads test' END,
			       CASE WHEN ? IN ('failed', 'confirmed') THEN now() END,
			       'console payout reads test', stamp.created, now()
			  FROM stamp LEFT JOIN chain_transactions AS landed ON landed.id = ?`,
			createdAgo.Seconds(), id, f.blockchainID, f.assetID, kind, wallet, source, maxFee, reference,
			destination, status, status, lastError, lastError, status, status, status, landed)
	})
	return id
}

// What a console read returned, one id or count per row, sorted.
func readIDs(rows []map[string]any, column string) []string {
	var found []string
	for _, row := range rows {
		found = append(found, fmt.Sprint(row[column]))
	}
	sort.Strings(found)
	return found
}

// Each console read of payouts, as the console's role runs it on a real schema: a sweep or a gas top-up is an internal
// move, never listed, counted, summed or shown beside the payout each read is checked with.
func TestTheConsoleReadsPayoutsAndNoInternalMove(t *testing.T) {
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TConsolePayoutReadsTreasury000001",
		"TConsolePayoutReadsDeposit00000001")
	// A queued row waits for the treasury's funds an hour; a failed and a confirmed one finished now.
	const funds = "treasury_funds_insufficient"
	of := map[string]map[string]string{}
	for _, kind := range []string{"payout", "sweep", "gas_top_up"} {
		of[kind] = map[string]string{
			"queued":    f.withdrawalOf(t, kind, "queued", time.Hour, funds).String(),
			"failed":    f.withdrawalOf(t, kind, "failed", 2*time.Hour, "").String(),
			"confirmed": f.withdrawalOf(t, kind, "confirmed", 2*time.Hour, "").String(),
		}
	}
	payouts := []string{of["payout"]["queued"], of["payout"]["failed"], of["payout"]["confirmed"]}
	all := slices.Concat(payouts, []string{of["sweep"]["queued"], of["sweep"]["failed"], of["sweep"]["confirmed"],
		of["gas_top_up"]["queued"], of["gas_top_up"]["failed"], of["gas_top_up"]["confirmed"]})
	array := "{" + strings.Join(all, ",") + "}"
	day := func(offset int) string { return time.Now().UTC().AddDate(0, 0, offset).Format(time.DateOnly) }
	codes := "{" + strings.Join(consoleStrings(t, "api/overview.ts", "TREASURY_FUNDS_CODES"), ",") + "}"

	sorted := func(ids ...string) []string { return slices.Sorted(slices.Values(ids)) }
	for _, read := range []struct {
		name, file, constant string
		args                 []any
		column               string
		want                 []string
	}{
		{"Home's attention", "api/overview.ts", "ATTENTION_SQL", nil, "id",
			sorted(of["payout"]["queued"], of["payout"]["failed"])},
		{"the queue a shortfall sums", "api/overview.ts", "QUEUED_SQL", []any{codes}, "queued_count", []string{"1"}},
		{"Home's latest payouts", "api/overview.ts", "LATEST_PAYOUTS_SQL", []any{"{" + f.blockchainID.String() + "}"},
			"id", sorted(payouts...)},
		{"the Payouts badge", "menuBadges.ts", "FAILED_PAYOUTS_SQL", nil, "n", []string{"1"}},
		{"money out", "api/networks.ts", "FLOW_SQL", []any{f.blockchainID, day(-1), day(1)}, "payouts",
			[]string{"1"}},
		{"a payout's page", "api/withdrawals.ts", "PAYOUT_SQL", []any{of["payout"]["queued"]}, "status",
			[]string{"queued"}},
		{"a sweep's id on a payout's page", "api/withdrawals.ts", "PAYOUT_SQL", []any{of["sweep"]["queued"]}, "status",
			nil},
		{"a top-up's id on a payout's page", "api/withdrawals.ts", "PAYOUT_SQL", []any{of["gas_top_up"]["queued"]},
			"status", nil},
		{"the Payouts list's evidence", "resources/withdrawals.ts", "EVIDENCE_SQL", []any{array}, "withdrawal_id",
			sorted(payouts...)},
	} {
		rows := caseRead(t, f.db, consoleSQL(t, read.file, read.constant), read.args...)
		if got := readIDs(rows, read.column); !slices.Equal(got, read.want) {
			t.Errorf("%s (%s) read %v, want %v", read.name, read.constant, got, read.want)
		}
	}
}

// A confirmed payout reads as undone once a reorg took its transaction, or ran it again as a failure: its page then
// offers "It was not paid", but not where the transaction a reorg took is not one the payout signed.
func TestTheConsoleNamesAConfirmedPayoutAReorgUndid(t *testing.T) {
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TConsoleUndoneReadsTreasury000001",
		"TConsoleUndoneReadsDeposit00000001")
	payout := f.withdrawalOf(t, "payout", "confirmed", time.Hour, "")
	expect := func(when string, undone, paymentReorged, offChain bool) {
		t.Helper()
		rows := caseRead(t, f.db, consoleSQL(t, "resources/withdrawals.ts", "EVIDENCE_SQL"), "{"+payout.String()+"}")
		if len(rows) != 1 || rows[0]["undone"] != undone || rows[0]["payment_reorged"] != paymentReorged ||
			rows[0]["off_chain"] != offChain {
			t.Errorf("%s: the evidence reads %v, want undone %v, payment_reorged %v and off_chain %v", when, rows, undone,
				paymentReorged, offChain)
		}
	}
	expect("on the chain", false, false, false)
	mustExec(t, f.db, `
		INSERT INTO treasury_incidents (id, blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
		SELECT gen_random_uuid(), blockchain_id, chain_transaction_id, ?, chain_asset_id, 1, 'confirmed_payout_failed'
		  FROM withdrawals WHERE id = ?`, f.walletID, payout)
	expect("landed again as a failure", true, false, false)
	reverted := f.effect(t, "reverted", "orphaned", "provisional", "balance_delta", "TConsoleUndoneReadsPayee00000001", "1").transactionID
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE withdrawals SET chain_transaction_id = ? WHERE id = ?`, reverted, payout)
	})
	expect("another's transaction off the chain", true, true, true)
	testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE chain_transactions SET tx_hash = repeat('ab', 32) WHERE id = ?`, reverted)
	})
	testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO signed_transaction_intents (id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation,
			       withdrawal_fencing_token, protocol, protocol_identity, tron_expiration, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
			       signer_key_reference, signed_by, signed_at, created_at)
			SELECT gen_random_uuid(), payout.id, payout.blockchain_id, payout.chain_asset_id, 1, 1, 'tron', '{}', now(),
			       landed.tx_hash, '\x01', sha256('\x01'), 'key', 'worker', now(), now()
			  FROM withdrawals AS payout JOIN chain_transactions AS landed ON landed.id = payout.chain_transaction_id
			 WHERE payout.id = ?`, payout)
	})
	expect("its own transaction off the chain", true, false, true)
}

// A payout's page says it waits for an operator by Cases' and Home's own rule, at any age and status: a case of it that
// asks for one, or an item a lane set aside, the payout or its case. The finished cases, kept for good, and what a lane
// still counts are not read.
func TestAPayoutsPageReadsWhetherItWaitsForAnOperator(t *testing.T) {
	const closed = 2000
	f := seedLiveFixture(t)
	sql := consoleSQL(t, "api/withdrawals.ts", "PAYOUT_SQL")
	expect := func(when string, payout uuid.UUID, want bool) {
		t.Helper()
		if rows := caseRead(t, f.db, sql, payout); len(rows) != 1 || rows[0]["needs_operator"] != want {
			t.Errorf("%s: the page reads %v, want needs_operator %v", when, rows, want)
		}
	}
	payout, neighbour := f.signingWithdrawal(t, "console-page-test"), f.signingWithdrawal(t, "console-page-test")
	intent := f.signIntent(t, payout, "console-page-test", tronHash())
	parked := uuid.New()
	mustExec(t, f.db, `INSERT INTO outbound_reconciliation_cases (id, blockchain_id, withdrawal_id,
		signed_transaction_intent_id, reason_code, created_by) VALUES (?, ?, ?, ?, 'unanswered', 'console-page-test')`,
		parked, f.blockchainID, payout, intent)
	setAside := func(lane string, item uuid.UUID, at string) {
		mustExec(t, f.db, `INSERT INTO lane_item_quarantine (lane, item_id, blockchain_id, failure_code, consecutive_failures,
			first_failed_at, quarantined_at) VALUES (?, ?, ?, 'refused', 5, now(), `+at+`)`, lane, item, f.blockchainID)
	}
	setAside("payout", payout, "NULL")
	expect("a case the lane still works on, and failures it still counts", payout, false)
	for lane, item := range map[string]uuid.UUID{"payout": payout, "reconciliation": parked} {
		mustExec(t, f.db, `DELETE FROM lane_item_quarantine`)
		setAside(lane, item, "now()")
		expect("set aside by the "+lane+" lane", payout, true)
		expect("beside one the "+lane+" lane set aside", neighbour, false)
	}
	mustExec(t, f.db, `DELETE FROM lane_item_quarantine`)
	mustExec(t, f.db, `UPDATE outbound_reconciliation_cases SET status = 'operator_attention', next_attempt_at = NULL,
		attention_reason_code = 'unanswered', attention_requested_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE id = ?`, parked)
	expect("a case that asks for an operator", payout, true)
	expect("beside one that asks for an operator", neighbour, false)

	testutil.WithTriggersDisabled(t, f.db, "outbound_reconciliation_cases", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO outbound_reconciliation_cases (id, blockchain_id, withdrawal_id, signed_transaction_intent_id,
			       generation, reason_code, status, next_attempt_at, resolution_code, resolution_actor_id, resolved_at, created_by)
			SELECT gen_random_uuid(), ?, ?, ?, 1 + n, 'unanswered', 'resolved', NULL, 'landed', 'lane', now(), 'console-page-test'
			  FROM generate_series(1, ?) AS n`, f.blockchainID, payout, intent, closed)
	})
	mustExec(t, f.db, `ANALYZE outbound_reconciliation_cases`)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		var plan string
		if err := console.Raw(`EXPLAIN (ANALYZE, FORMAT JSON) `+gormPlaceholders(sql), neighbour).Row().Scan(&plan); err != nil {
			t.Fatal(err)
		}
		if walked := rowsWalked(t, plan, "outbound_reconciliation_cases"); walked > 5 {
			t.Errorf("a payout's page walked %d cases past %d finished ones:\n%s", walked, closed, plan)
		}
	})
}

// Sweeps finish beside payouts and are never pruned: Home's newest payouts and a network's money out stay one read of
// the payouts' own rows by index, however many internal moves finished since.
func TestTheConsolesPayoutReadsWalkNoInternalMove(t *testing.T) {
	const moves, budget = 2000, 20
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TConsolePayoutScaleTreasury000001",
		"TConsolePayoutScaleDeposit00000001")
	f.withdrawalOf(t, "payout", "confirmed", 48*time.Hour, "")
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
				max_fee_atomic, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, failure_code, failure_message, completed_at, requested_by,
				created_at, updated_at)
			SELECT gen_random_uuid(), ?, ?, 'sweep', ?, ?, 1, 1, 'address', ?, 'normal', 'failed', NULL,
			       'sweep_stale', 'console payout scale test', now(), 'console payout scale test',
			       now() - interval '1 minute', now()
			  FROM generate_series(1, ?)`,
			f.blockchainID, f.assetID, f.depositID, f.depositAddress, f.walletAddress, moves)
	})
	mustExec(t, f.db, `ANALYZE withdrawals`)
	day := func(offset int) string { return time.Now().UTC().AddDate(0, 0, offset).Format(time.DateOnly) }
	for _, read := range []struct {
		name, file, constant string
		args                 []any
	}{
		{"Home's latest payouts", "api/overview.ts", "LATEST_PAYOUTS_SQL", []any{"{" + f.blockchainID.String() + "}"}},
		{"money out", "api/networks.ts", "FLOW_SQL", []any{f.blockchainID, day(-3), day(1)}},
	} {
		testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
			if err := console.Transaction(func(tx *gorm.DB) error {
				// An index or nothing: a sequential scan reads everything, which the planner may pick at this size.
				if err := tx.Exec(`SET LOCAL enable_seqscan = off`).Error; err != nil {
					return err
				}
				// Each $n occurrence bound to its argument, as caseRead binds them.
				var bound []any
				sql := regexp.MustCompile(`\$(\d+)`).ReplaceAllStringFunc(consoleSQL(t, read.file, read.constant),
					func(placeholder string) string {
						n, _ := strconv.Atoi(placeholder[1:])
						bound = append(bound, read.args[n-1])
						return "?"
					})
				var plan string
				if err := tx.Raw(`EXPLAIN (ANALYZE, FORMAT JSON) `+sql, bound...).Row().Scan(&plan); err != nil {
					return err
				}
				if walked := rowsWalked(t, plan, "withdrawals"); walked > budget {
					t.Errorf("%s walked %d withdrawals past %d internal moves, want its payouts alone:\n%s",
						read.name, walked, moves, plan)
				}
				return nil
			}); err != nil {
				t.Fatalf("plan %s: %v", read.name, err)
			}
		})
	}
}

// Every row of table a plan's nodes fetched, kept or filtered out, per loop.
func rowsWalked(t *testing.T, plan, table string) int64 {
	t.Helper()
	var nodes []map[string]any
	if err := json.Unmarshal([]byte(plan), &nodes); err != nil || len(nodes) != 1 {
		t.Fatalf("decode the plan: %v\n%s", err, plan)
	}
	var walked float64
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		if node["Relation Name"] == table {
			loops, _ := node["Actual Loops"].(float64)
			for _, key := range []string{"Actual Rows", "Rows Removed by Filter", "Rows Removed by Index Recheck"} {
				count, _ := node[key].(float64)
				walked += count * loops
			}
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			walk(child.(map[string]any))
		}
	}
	walk(nodes[0]["Plan"].(map[string]any))
	return int64(walked)
}

// A Tron or EVM lane names a queued payout the treasury cannot fund on its asset's headroom row, not on the payout: the
// Payouts list, Home's attention, latest and shortfall read it as the merchant API does (sqlfrag.TreasuryShort), as the
// console's role runs them, and never for a sweep, a gas top-up or a payout no longer queued.
func TestTheConsoleNamesAPayoutTheTreasuryCannotFundFromItsAssetsHeadroom(t *testing.T) {
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TConsoleHeadroomReadsTreasury0001",
		"TConsoleHeadroomReadsDeposit00001")
	of := map[string]string{}
	for _, kind := range []string{"payout", "sweep", "gas_top_up"} {
		of[kind] = f.withdrawalOf(t, kind, "queued", time.Hour, "").String()
	}
	failed := f.withdrawalOf(t, "payout", "failed", 2*time.Hour, "").String()
	ids := "{" + strings.Join([]string{of["payout"], of["sweep"], of["gas_top_up"], failed}, ",") + "}"
	network := "{" + f.blockchainID.String() + "}"
	codes := "{" + strings.Join(consoleStrings(t, "api/overview.ts", "TREASURY_FUNDS_CODES"), ",") + "}"
	waitOf := func(rows []map[string]any, id string) any {
		for _, row := range rows {
			if fmt.Sprint(row["id"]) == id {
				return row["last_error"]
			}
		}
		t.Fatalf("%s is not listed", id)
		return nil
	}
	// Another asset the treasury is short of says nothing of these payouts.
	mustExec(t, f.db, `INSERT INTO treasury_payout_headroom (blockchain_id, chain_asset_id, fundable, covered)
		VALUES (?, ?, 0, 5)`, f.blockchainID, f.tokenCoin(t, "USDT"))
	for _, read := range []struct {
		name, fundable, covered, age string
		named                        bool
	}{
		// Every payout of the fixture is 1.
		{"a treasury one unit short", "0.999999", "1", "0 seconds", true},
		{"a treasury that funds it exactly", "1", "5", "0 seconds", false},
		{"a ledger one unit short", "0", "0.999999", "0 seconds", false},
		{"a reading over 5 minutes old", "0", "5", "5 minutes 1 second", false},
	} {
		mustExec(t, f.db, `
			INSERT INTO treasury_payout_headroom (blockchain_id, chain_asset_id, fundable, covered, read_at)
			VALUES (?, ?, ?::numeric, ?::numeric, clock_timestamp() - ?::interval)
			ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE
			   SET fundable = EXCLUDED.fundable, covered = EXCLUDED.covered, read_at = EXCLUDED.read_at`,
			f.blockchainID, f.assetID, read.fundable, read.covered, read.age)
		var wantShort, wantQueued []string
		var wantWait any
		if read.named {
			wantShort, wantQueued, wantWait = []string{of["payout"]}, []string{"1"}, "treasury_funds_insufficient"
		}
		short := readIDs(caseRead(t, f.db, consoleSQL(t, "resources/withdrawals.ts", "TREASURY_SHORT_SQL"), ids),
			"withdrawal_id")
		queued := readIDs(caseRead(t, f.db, consoleSQL(t, "api/overview.ts", "QUEUED_SQL"), codes), "queued_count")
		attention := caseRead(t, f.db, consoleSQL(t, "api/overview.ts", "ATTENTION_SQL"))
		latest := caseRead(t, f.db, consoleSQL(t, "api/overview.ts", "LATEST_PAYOUTS_SQL"), network)
		if !slices.Equal(short, wantShort) || !slices.Equal(queued, wantQueued) ||
			waitOf(attention, of["payout"]) != wantWait || waitOf(latest, of["payout"]) != wantWait ||
			waitOf(attention, failed) != nil || waitOf(latest, failed) != nil {
			t.Fatalf("%s: the list names %v, the shortfall counts %v, Home's attention and latest wait for %v and %v "+
				"(the failed one %v and %v); want %v, %v and %v", read.name, short, queued,
				waitOf(attention, of["payout"]), waitOf(latest, of["payout"]), waitOf(attention, failed),
				waitOf(latest, failed), wantShort, wantQueued, wantWait)
		}
	}
}
