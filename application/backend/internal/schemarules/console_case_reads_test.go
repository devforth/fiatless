package schemarules

import (
	"fmt"
	"os"
	"path/filepath"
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

// The Cases page's and the network page's reads, as the console's role runs them on a real schema.

// The console's statement with its $n parameters, each occurrence bound to its argument, run as fiatless_admin.
func caseRead(t *testing.T, db *gorm.DB, sql string, args ...any) []map[string]any {
	t.Helper()
	var bound []any
	sql = regexp.MustCompile(`\$(\d+)`).ReplaceAllStringFunc(sql, func(placeholder string) string {
		n, _ := strconv.Atoi(placeholder[1:])
		bound = append(bound, args[n-1])
		return "?"
	})
	var rows []map[string]any
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		// A session 14 hours off UTC: a read that takes its days from the session's zone fails here.
		if err := console.Exec(`SET TIME ZONE 'Pacific/Kiritimati'`).Error; err != nil {
			t.Fatal(err)
		}
		if err := console.Raw(sql, bound...).Scan(&rows).Error; err != nil {
			t.Fatalf("the console's read as fiatless_admin: %v\n%s", err, sql)
		}
	})
	return rows
}

func timeAt(t *testing.T, value string) *time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		t.Fatal(err)
	}
	return &at
}

func columnsOf(rows []map[string]any) []string {
	var columns []string
	for column := range rows[0] {
		columns = append(columns, column)
	}
	sort.Strings(columns)
	return columns
}

// A token of the fixture's network under a coin of its own: what the cases name an asset by.
func (f *balanceFixture) tokenCoin(t *testing.T, symbol string) uuid.UUID {
	t.Helper()
	coin, token := uuid.New(), uuid.New()
	contract := "TConsoleCaseReadToken" + symbol + strings.Repeat("0", 12-len(symbol))
	mustExec(t, f.db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, ?, ?)`,
		coin, strings.ToLower(symbol)+"-"+token.String()[:8], symbol+" coin", symbol)
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision,
			state, reason_code
		) SELECT ?, blockchain_id, ?, 'tron:trc20:' || ?::text, 'tron_trc20', 'atomic_integer', 6,
		         jsonb_build_object('contract_address', ?::text), registered_revision,
		         'pending_validation', 'admitted_pending_validation'
		    FROM chain_assets WHERE id = ?`, token, coin, contract, contract, f.assetID)
	return token
}

// A customer's page lists every coin its network takes deposits in, a zero for one that never came, and any other coin
// the address holds: money in a token whose deposits were turned off stays in sight.
func TestACustomersAssetsAreWhatItsNetworkTakesAndWhatTheAddressHolds(t *testing.T) {
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TConsoleCaseReadTreasury000000005", "TConsoleCaseReadDeposit0000000005")
	switched := func(symbol string, deposits bool) uuid.UUID {
		token := f.tokenCoin(t, symbol)
		mustExec(t, f.db, `
			UPDATE chain_assets SET state = 'active', reason_code = NULL, deposit_enabled = ?, verified_position = 7,
			       verification = '{"source": "test"}', updated_at = clock_timestamp() WHERE id = ?`, deposits, token)
		return token
	}
	pay := func(asset uuid.UUID, txState, finality, address, amount string) {
		native := f.assetID
		defer func() { f.assetID = native }()
		f.assetID = asset
		f.effect(t, txState, "canonical", finality, "balance_delta", address, amount)
	}
	switched("ON", true)
	switched("OFF", false)
	held, listed := switched("HELD", false), f.tokenCoin(t, "LISTED")
	f.tokenCoin(t, "UNUSED")
	pay(held, "confirmed", "confirmed", f.depositAddress, "5.50")
	pay(held, "detected", "provisional", f.depositAddress, "1")
	pay(listed, "confirmed", "confirmed", f.depositAddress, "3")
	// Another address's money is not this customer's.
	pay(f.assetID, "confirmed", "confirmed", f.walletAddress, "9")

	var got []string
	for _, row := range caseRead(t, f.db, consoleSQL(t, "api/customerAssets.ts", "ASSETS_SQL"), f.depositID) {
		got = append(got, fmt.Sprintf("%v pending %v balance %v", row["symbol"], row["pending"], row["balance"]))
	}
	want := []string{"BVC pending 0 balance 0", "HELD pending 1 balance 5.5", "LISTED pending 0 balance 3",
		"ON pending 0 balance 0"}
	if !slices.Equal(got, want) {
		t.Errorf("the customer's assets = %q\nwant %q", got, want)
	}
}

// Open, closed or every incident, newest first, with its block; the acknowledger only when the viewer reads the trail.
func TestTheConsoleListsTreasuryIncidentsByStateAsItsOwnRole(t *testing.T) {
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TConsoleCaseReadTreasury000000002", "TConsoleCaseReadDeposit0000000009")
	raise := func(amount string, hoursAgo int) uuid.UUID {
		moved := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", f.walletAddress, amount)
		id := uuid.New()
		mustExec(t, f.db, `
			INSERT INTO treasury_incidents (id, blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind,
			                                detected_at)
			VALUES (?, ?, ?, ?, ?, ?::numeric, 'outside_outflow', clock_timestamp() - make_interval(hours => ?))`,
			id, f.blockchainID, moved.transactionID, f.walletID, f.assetID, amount, hoursAgo)
		return id
	}
	older, newer := raise("-2", 2), raise("-1", 1)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		if err := console.Exec(`UPDATE treasury_incidents SET acknowledged_at = clock_timestamp(),
			acknowledged_by = 'ops@example.com', acknowledgement_reason = 'Moved to the old deployment' WHERE id = ?`,
			older).Error; err != nil {
			t.Fatalf("the console acknowledges: %v", err)
		}
	})
	sql := consoleSQL(t, "api/treasuryIncidents.ts", "INCIDENTS_SQL")
	read := func(state string, actor bool) []string {
		var got []string
		for _, row := range caseRead(t, f.db, sql, nil, state, actor) {
			got = append(got, fmt.Sprintf("%v %v %v %v %v %v", row["id"], row["amount"], row["symbol"], row["block"],
				row["acknowledged_by"], row["reason"]))
		}
		return got
	}
	open := fmt.Sprintf("%s -1 BVC 100 <nil> <nil>", newer)
	acknowledged := func(by string) string {
		return fmt.Sprintf("%s -2 BVC 100 %s Moved to the old deployment", older, by)
	}
	for _, tc := range []struct {
		state string
		actor bool
		want  []string
	}{
		{"open", true, []string{open}},
		{"closed", true, []string{acknowledged("ops@example.com")}},
		{"closed", false, []string{acknowledged("<nil>")}},
		{"all", true, []string{open, acknowledged("ops@example.com")}},
	} {
		if got := read(tc.state, tc.actor); !slices.Equal(got, tc.want) {
			t.Errorf("%s (acknowledger shown %v) = %v\nwant %v", tc.state, tc.actor, got, tc.want)
		}
	}
	if rows := caseRead(t, f.db, sql, uuid.New(), "all", true); len(rows) != 0 {
		t.Errorf("another network's incidents = %v, want none", rows)
	}
}

// A confirmed payout, as the lanes leave one; its lifecycle's own guards are not what this read is about.
func (f *paymentFixture) confirmedPayout(t *testing.T, asset uuid.UUID, amount, completed string) {
	t.Helper()
	landed := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", f.walletAddress, "-"+amount)
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, chain_transaction_id, tx_hash, broadcast_at,
				completed_at, requested_by, external_id, created_at, updated_at
			) SELECT gen_random_uuid(), ?, ?, ?::numeric, 'address', 'TConsoleCaseReadPayee00000000001',
			         'normal', 'confirmed', NULL, payment.id, payment.tx_hash, ?::timestamptz - interval '1 minute',
			         ?::timestamptz, 'console case reads test', 'flow-' || gen_random_uuid(),
			         ?::timestamptz - interval '1 hour', ?::timestamptz
			    FROM chain_transactions AS payment WHERE payment.id = ?`,
			f.blockchainID, asset, amount, completed, completed, completed, completed,
			landed.transactionID)
	})
}

// Payments in by their block's UTC day and payouts out by their creation's, the times their lists filter on, per asset
// and named by its coin; the window's edges, a pending payment and another network's money stay out.
func TestTheConsoleSumsANetworksMoneyInAndOutPerUTCDayAsItsOwnRole(t *testing.T) {
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TConsoleCaseReadTreasury000000003", "TConsoleCaseReadDeposit0000000004")
	token := f.tokenCoin(t, "USDT")
	pay := func(amount, at string) {
		paid := f.transfer(t, f.depositAddress, amount, "TConsoleCaseReadOutsider000000001")
		f.place(t, paid, 100, timeAt(t, at))
	}
	pay("1.5", "2026-11-20T23:59:59.999999Z")
	pay("2", "2026-11-21T00:00:00Z")
	pay("0.25", "2026-11-21T08:00:00Z")
	pay("7", "2026-11-19T23:59:59Z") // before the window
	pay("9", "2026-11-22T00:00:00Z") // after it
	pending := f.effect(t, "detected", "canonical", "provisional", "balance_delta", f.depositAddress, "3")
	f.place(t, pending, 100, timeAt(t, "2026-11-21T09:00:00Z"))
	f.confirmedPayout(t, token, "4.000000000000000001", "2026-11-21T10:00:00Z")
	// Created an hour before it confirmed: the first at the window's start, the second on the 21st though confirmed on the
	// 22nd, the last after the window.
	f.confirmedPayout(t, f.assetID, "0.5", "2026-11-20T01:00:00Z")
	f.confirmedPayout(t, f.assetID, "0.125", "2026-11-22T00:30:00Z")
	f.confirmedPayout(t, f.assetID, "8", "2026-11-22T01:00:00Z")

	sql := consoleSQL(t, "api/networks.ts", "FLOW_SQL")
	flow := func(from, to string) []string {
		var got []string
		for _, row := range caseRead(t, f.db, sql, f.blockchainID, from, to) {
			got = append(got, fmt.Sprintf("%v %v in %v/%v out %v/%v", row["day"], row["symbol"], row["in_amount"],
				row["payments"], row["out_amount"], row["payouts"]))
		}
		return got
	}
	want := []string{
		"2026-11-20 BVC in 1.5/1 out 0.5/1",
		"2026-11-21 BVC in 2.25/2 out 0.125/1",
		"2026-11-21 USDT in 0/0 out 4.000000000000000001/1",
	}
	if got := flow("2026-11-20", "2026-11-21"); !slices.Equal(got, want) {
		t.Errorf("money in and out = %v\nwant %v", got, want)
	}
	// The 17th and 18th moved nothing: no row, the page draws them empty.
	if got := flow("2026-11-17", "2026-11-21"); !slices.Equal(got, append([]string{"2026-11-19 BVC in 7/1 out 0/0"}, want...)) {
		t.Errorf("money in and out from the 17th = %v", got)
	}
	if rows := caseRead(t, f.db, sql, uuid.New(), "2026-11-01", "2026-11-30"); len(rows) != 0 {
		t.Errorf("another network's money = %v, want none", rows)
	}
}

// Every "What to do" link names a section of the docs site's alert pages, on the page the console links, and every
// incident and gap kind has a line, so a section a page change moves or a kind a migration adds fails here until the
// map follows. The section a treasury incident opens names its kind, so advice that moves takes its link along.
func TestEveryCaseRunbookLinkNamesARunbookHeading(t *testing.T) {
	source, err := os.ReadFile("../../../frontend/admin-app/custom/shared/runbooks.ts")
	if err != nil {
		t.Fatal(err)
	}
	read := func(constant, entry string) map[string]string {
		block := regexp.MustCompile(`(?s)export const ` + constant + `[^=]*= \{(.*?)\}( as const)?;`).FindSubmatch(source)
		if block == nil {
			t.Fatalf("custom/shared/runbooks.ts holds no %s", constant)
		}
		pairs := map[string]string{}
		for _, pair := range regexp.MustCompile(`(?m)^\s*(`+entry+`): "([A-Za-z]+)",`).FindAllSubmatch(block[1], -1) {
			pairs[string(pair[1])] = string(pair[2])
		}
		return pairs
	}
	sections, pages := read("RUNBOOK_SECTIONS", `[a-z_]+`), read("RUNBOOK_PAGES", `[A-Za-z]+`)
	// The site anchors a section at its heading's {#id}: the heading in lower case.
	sectionText := map[string]string{}
	for _, page := range []string{"payouts", "deposits", "history"} {
		text, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "docs-site", "operate", "alerts", page+".md"))
		if err != nil {
			t.Fatal(err)
		}
		// A section's own text ends at the next heading of any level.
		for _, section := range regexp.MustCompile(`(?m)^#{2,4} `).Split(string(text), -1) {
			first, body, _ := strings.Cut(section, "\n")
			heading := regexp.MustCompile(`^(\S+) \{#([a-z]+)\}$`).FindStringSubmatch(first)
			if heading != nil && strings.ToLower(heading[1]) == heading[2] {
				sectionText[page+"#"+heading[1]] = body
			}
		}
	}
	if len(sections) < 10 || len(pages) < 5 || len(sectionText) < 20 {
		t.Fatalf("premise: read %d links, %d pages and %d headings", len(sections), len(pages), len(sectionText))
	}
	for kind, heading := range sections {
		if _, found := sectionText[pages[heading]+"#"+heading]; !found {
			t.Errorf("the %s link names %q on the %q alert page, which has no section anchored #%s", kind, heading,
				pages[heading], strings.ToLower(heading))
		}
	}
	db := testutil.NewPostgresDB(t)
	for _, check := range []string{"ck_treasury_incidents_kind", "ck_deposit_gap_incidents_kind"} {
		var definition string
		if err := db.Raw(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = ?`, check).
			Row().Scan(&definition); err != nil {
			t.Fatal(err)
		}
		kinds := regexp.MustCompile(`'([a-z_]+)'::text`).FindAllStringSubmatch(definition, -1)
		if len(kinds) < 2 {
			t.Fatalf("premise: %s names %v", check, kinds)
		}
		for _, kind := range kinds {
			if sections[kind[1]] == "" {
				t.Errorf("%s allows %q, which custom/shared/runbooks.ts links to no runbook section", check, kind[1])
			} else if opened := pages[sections[kind[1]]] + "#" + sections[kind[1]]; check == "ck_treasury_incidents_kind" &&
				!regexp.MustCompile(`\b`+kind[1]+`\b`).MatchString(sectionText[opened]) {
				t.Errorf("the incident kind %s opens %s, which does not name it", kind[1], opened)
			}
		}
	}
}

// The alarm's outflow behind 2,000 other transactions of its asset, on statistics from before them and on none: it reads
// the alarm's own address alone, never the asset's history.
func TestTheAlarmsOutflowReadsOnlyItsOwnAddress(t *testing.T) {
	const others = 2000
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TOutflowReadsTreasury000000000001", "TOutflowReadsDeposit0000000000001")
	mustExec(t, f.db, `ANALYZE`)
	other := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", "TOutflowReadsStranger000000000001", "1")
	for _, statement := range []string{
		`INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_position, state, effective_policy_id,
		     effective_policy_version, required_confirmation_count, current_confirmation_count,
		     remaining_confirmation_count, progress_percent, required_position, confirmed_at,
		     confirmation_calculated_at, scanner_stale)
		 SELECT md5('other:' || n)::uuid, blockchain_id, 'other:' || n, inclusion_position, state, effective_policy_id,
		        effective_policy_version, required_confirmation_count, current_confirmation_count,
		        remaining_confirmation_count, progress_percent, required_position, now(), now(), false
		   FROM chain_transactions, generate_series(1, @others) AS n WHERE id = @transaction`,
		`INSERT INTO chain_events (id, blockchain_id, chain_transaction_id, block_position, event_key, tx_id, event_kind,
		     source, status, finality, allowlist_revision, event_time)
		 SELECT md5('other:' || n)::uuid, blockchain_id, md5('other:' || n)::uuid, 1, 'other:' || n, 'other:' || n,
		        event_kind, source, status, finality, allowlist_revision, event_time
		   FROM chain_events, generate_series(1, @others) AS n WHERE id = @event`,
		`INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount,
		     raw_amount, kind)
		 SELECT gen_random_uuid(), blockchain_id, md5('other:' || n)::uuid, 'other:' || n, 0, chain_asset_id, address,
		        amount, raw_amount, kind
		   FROM chain_effects, generate_series(1, @others) AS n WHERE event_id = @event`,
	} {
		mustExec(t, f.db, statement, map[string]any{"others": others, "transaction": other.transactionID, "event": other.eventID})
	}
	// Two spends at the alarm's address that name no wallet, below its block.
	for range 2 {
		spend := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", f.depositAddress, "-1")
		testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE chain_effects SET wallet_id = NULL WHERE event_id = ?`, spend.eventID)
			mustExec(t, tx, `UPDATE chain_events SET block_position = 100 WHERE id = ?`, spend.eventID)
		})
	}
	var alarm uuid.UUID
	if err := f.db.Raw(`
		INSERT INTO deposit_gap_incidents (blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, chain_balance,
		                                   ledger_balance, delta)
		VALUES (?, ?, ?, 'ledger_above_chain', 100, 0, 40, -40) RETURNING id`, f.blockchainID, f.depositID, f.assetID).
		Row().Scan(&alarm); err != nil {
		t.Fatal(err)
	}
	for _, state := range []struct{ label, sql string }{
		{"statistics from before the others", ""}, {"no statistics", clearStatistics}, {"fresh statistics", "ANALYZE"},
	} {
		if state.sql != "" {
			mustExec(t, f.db, state.sql)
		}
		testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
			if err := console.Transaction(func(tx *gorm.DB) error {
				before := testutil.RowsRead(t, tx, "chain_effects")
				var rows []map[string]any
				if err := tx.Raw(strings.ReplaceAll(consoleSQL(t, "api/depositGaps.ts", "OUTFLOW_SQL"), "$1", "?"), alarm).
					Scan(&rows).Error; err != nil {
					return err
				}
				read := testutil.RowsRead(t, tx, "chain_effects") - before
				t.Logf("%s: read %d effects and index entries", state.label, read)
				if len(rows) != 1 || rows[0]["tx_hash"] == nil {
					t.Errorf("%s: the outflow is %v, want the spend no wallet names", state.label, rows)
				}
				if read > 20 {
					t.Errorf("%s: the outflow read %d effects and index entries, want its address's two", state.label, read)
				}
				return nil
			}); err != nil {
				t.Fatalf("%s: %v", state.label, err)
			}
		})
	}
}
