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
	mustExec(t, f.db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, ?, ?)`,
		coin, strings.ToLower(symbol)+"-"+token.String()[:8], symbol+" coin", symbol)
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision,
			state, reason_code
		) SELECT ?, blockchain_id, ?, 'tron:trc20:TConsoleCaseReadToken000000000001', 'tron_trc20', 'atomic_integer', 6,
		         '{"contract_address": "TConsoleCaseReadToken000000000001"}', registered_revision,
		         'pending_validation', 'admitted_pending_validation'
		    FROM chain_assets WHERE id = ?`, token, coin, f.assetID)
	return token
}

// Another customer address on the fixture's network, asking for the native asset.
func (f *paymentFixture) anotherCustomer(t *testing.T, index int, address string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT ?, ?, meta_id, ?, ? FROM wallets WHERE id = ?`, id, address, index, fmt.Sprintf("m/44h/0h/0h/0/%d", index),
		f.walletID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id,
			actual_address_type, address, status, requested_by
		) VALUES (?, ?, ?, ?, 'default', ?, 'active', 'console case reads test')`,
		id, f.blockchainID, id, "customer-"+address[len(address)-4:], address)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id)
		SELECT ?, blockchain_id, id FROM chain_assets WHERE id = ?`,
		id, f.assetID)
	return id
}

// Arrivals per payment and asset, closed ones per decision, each with the coin asked for and no address; the decider
// only when the console's route says the viewer reads the audit trail.
func TestTheConsoleListsArrivalsPerPaymentAsItsOwnRole(t *testing.T) {
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TConsoleCaseReadTreasury000000001", "TConsoleCaseReadDeposit0000000001")
	token := f.tokenCoin(t, "USDC")
	second := f.anotherCustomer(t, 2, "TConsoleCaseReadDeposit0000000002")
	third := f.anotherCustomer(t, 3, "TConsoleCaseReadDeposit0000000003")
	airdrop := f.transfer(t, "TConsoleCaseReadElsewhere00000001", "1", "")
	test := f.transfer(t, "TConsoleCaseReadElsewhere00000002", "1", "")
	audit := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'ops@example.com', 'unrequested_arrival.payment_dismissed', 'chain_transaction', ?, '{}',
		        clock_timestamp())`,
		audit, test.transactionID)
	incident := func(wallet uuid.UUID, amount, status string) uuid.UUID {
		id := uuid.New()
		closed := status != "open"
		mustExec(t, f.db, `
			INSERT INTO unrequested_arrival_incidents (
				id, blockchain_id, deposit_wallet_id, chain_asset_id, amount, status, detected_at, closed_at, decided_by,
				decision_reason, audit_event_id
			) VALUES (?, ?, ?, ?, ?::numeric, ?, clock_timestamp() - interval '1 hour', CASE WHEN ? THEN clock_timestamp() END,
			          CASE WHEN ? THEN 'ops@example.com' END, CASE WHEN ? THEN 'Test transfer from the merchant' END,
			          CASE WHEN ? THEN ?::uuid END)`,
			id, f.blockchainID, wallet, token, amount, status, closed, closed, closed, closed, audit)
		return id
	}
	share := func(incident, payment uuid.UUID, amount string) {
		mustExec(t, f.db, `INSERT INTO unrequested_arrival_payments (incident_id, chain_transaction_id, amount)
			VALUES (?, ?, ?::numeric)`, incident, payment, amount)
	}
	share(incident(f.depositID, "10", "open"), airdrop.transactionID, "10")
	share(incident(second, "20.000000000000000001", "open"), airdrop.transactionID, "20.000000000000000001")
	share(incident(third, "5", "dismissed"), test.transactionID, "5")

	read := func(state string, network uuid.UUID, actor bool) []string {
		rows := caseRead(t, f.db, consoleSQL(t, "api/paymentArrivals.ts", "ARRIVALS_SQL"), state, network, actor)
		var got []string
		for _, row := range rows {
			if columns := columnsOf(rows); !slices.Equal(columns, []string{"addresses", "amount", "asked_for",
				"blockchain_id", "chain_asset_id", "chain_name", "closed_at", "decided_by", "first_seen", "network",
				"reason", "status", "symbol", "transaction_id", "tx_hash"}) {
				t.Fatalf("the arrivals list answers %v", columns)
			}
			got = append(got, fmt.Sprintf("%v %v %v %v %v %v %v %v %v %v", row["transaction_id"], row["chain_name"],
				row["network"], row["symbol"], row["amount"], row["addresses"], row["asked_for"], row["status"],
				row["decided_by"], row["reason"]))
		}
		return got
	}
	const network = "Balance view test testnet" // the fixture's chain name and network, as every console read names it
	open := fmt.Sprintf("%s %s USDC 30.000000000000000001 2 {BVC} open <nil> <nil>", airdrop.transactionID, network)
	dismissed := func(by string) string {
		return fmt.Sprintf("%s %s USDC 5 1 {BVC} dismissed %s Test transfer from the merchant", test.transactionID,
			network, by)
	}
	for _, tc := range []struct {
		state string
		actor bool
		want  []string
	}{
		{"open", true, []string{open}},
		{"closed", true, []string{dismissed("ops@example.com")}},
		{"closed", false, []string{dismissed("<nil>")}},
		{"all", false, []string{dismissed("<nil>"), open}},
	} {
		got := read(tc.state, f.blockchainID, tc.actor)
		sort.Strings(got)
		want := slices.Clone(tc.want)
		sort.Strings(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s (decider shown %v) = %v\nwant %v", tc.state, tc.actor, got, want)
		}
	}
	if got := read("all", uuid.New(), true); len(got) != 0 {
		t.Errorf("another network's arrivals = %v, want none", got)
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
// map follows.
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
	headings := map[string]bool{}
	for _, page := range []string{"payouts", "deposits", "history"} {
		text, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "docs-site", "operate", "alerts", page+".md"))
		if err != nil {
			t.Fatal(err)
		}
		for _, heading := range regexp.MustCompile(`(?m)^#{2,4} (\S+) \{#([a-z]+)\}$`).FindAllSubmatch(text, -1) {
			if strings.ToLower(string(heading[1])) == string(heading[2]) {
				headings[page+"#"+string(heading[1])] = true
			}
		}
	}
	if len(sections) < 10 || len(pages) < 5 || len(headings) < 20 {
		t.Fatalf("premise: read %d links, %d pages and %d headings", len(sections), len(pages), len(headings))
	}
	for kind, heading := range sections {
		if !headings[pages[heading]+"#"+heading] {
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
			}
		}
	}
}
