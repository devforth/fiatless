package schemaupgrade

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// The console's reads for topping up the treasury, its payout shortfall and its holdings, run as the console's role on
// a real schema: the TypeScript suite fakes the database, so only here do the grants, the columns and the rules meet.

// Every string an `export const name = [...]` array literal holds in the console's source file.
func consoleStrings(t *testing.T, file, name string) []string {
	t.Helper()
	source, err := os.ReadFile("../../../frontend/admin-app/" + file)
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`(?s)export const ` + name + ` = \[(.*?)\];`).FindSubmatch(source)
	if found == nil {
		t.Fatalf("%s holds no %s", file, name)
	}
	var values []string
	for _, quoted := range regexp.MustCompile(`"([^"]*)"`).FindAllSubmatch(found[1], -1) {
		values = append(values, string(quoted[1]))
	}
	return values
}

// The console's statement as its role runs it; $n placeholders become gorm's.
func asConsole(t *testing.T, db *gorm.DB, sql string, args ...any) []map[string]any {
	t.Helper()
	sql = regexp.MustCompile(`\$\d+`).ReplaceAllString(sql, "?")
	var rows []map[string]any
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		if err := console.Raw(sql, args...).Scan(&rows).Error; err != nil {
			t.Fatalf("the console's read as fiatless_admin: %v\n%s", err, sql)
		}
	})
	return rows
}

// A seeded effect placed in a block at a time, as the scanner records one; the kept movement follows its event.
func (f *balanceFixture) place(t *testing.T, seeded seededEffect, position int64, at *time.Time) {
	t.Helper()
	mustExec(t, f.db, `UPDATE chain_events SET block_position = ?, event_time = ? WHERE id = ?`, position, at, seeded.eventID)
}

func TestTheConsoleListsOnlyOutsideMoneyArrivingAtTheTreasury(t *testing.T) {
	t.Cleanup(startPostgres(t))
	treasury, deposit := "TConsoleReceiveTreasuryAddress0001", "TConsoleReceiveDepositAddress00001"
	f := seedPaymentFixture(t, "tron", "2b6653dc", treasury, deposit)

	confirming := f.effect(t, "confirming", "canonical", "provisional", "balance_delta", treasury, "5")
	detected := f.effect(t, "detected", "canonical", "provisional", "balance_delta", treasury, "7.000001")
	// Each of these carries its own amount, so a leak names itself.
	f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", treasury, "100")
	sweep := f.effect(t, "detected", "canonical", "provisional", "balance_delta", deposit, "-40")
	f.effectOn(t, sweep, 1, "balance_delta", treasury, "40")
	f.effect(t, "confirming", "canonical", "provisional", "balance_delta", treasury, "-10")
	f.effect(t, "detected", "canonical", "provisional", "balance_delta", deposit, "3")
	f.effect(t, "reverted", "orphaned", "provisional", "balance_delta", treasury, "9")

	rows := asConsole(t, f.db, consoleSQL(t, "api/receive.ts", "RECEIVE_INCOMING_SQL"))
	var got []string
	for _, row := range rows {
		got = append(got, fmt.Sprintf("%v %v %v %v", row["chain_transaction_id"], row["amount"], row["state"], row["blockchain_id"]))
	}
	sort.Strings(got)
	want := []string{
		fmt.Sprintf("%s 5 confirming %s", confirming.transactionID, f.blockchainID),
		fmt.Sprintf("%s 7.000001 detected %s", detected.transactionID, f.blockchainID),
	}
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Errorf("incoming = %v\nwant       %v", got, want)
	}
	for _, row := range rows {
		for column := range row {
			if strings.Contains(column, "hash") || strings.Contains(column, "address") || strings.Contains(column, "sender") {
				t.Errorf("incoming answers %s, which leads to the treasury's address", column)
			}
		}
	}
}

func TestTheConsoleReadsWhereToTopUpAsItsOwnRole(t *testing.T) {
	t.Cleanup(startPostgres(t))
	treasury := "TConsoleReceiveTreasuryAddress0002"
	f := seedPaymentFixture(t, "tron", "2b6653dc", treasury, "TConsoleReceiveDepositAddress00002")

	networks := asConsole(t, f.db, consoleSQL(t, "api/receive.ts", "RECEIVE_NETWORKS_SQL"))
	if len(networks) != 1 || networks[0]["blockchain_id"] != f.blockchainID.String() || networks[0]["chain_code"] == nil {
		t.Errorf("the networks with a treasury = %v, want the fixture's, with its family code", networks)
	}
	statuses := asConsole(t, f.db, consoleSQL(t, "api/receive.ts", "RECEIVE_STATUS_SQL"))
	if len(statuses) != 1 || statuses[0]["chain_asset_id"] != f.assetID.String() || statuses[0]["counted"] != false {
		t.Errorf("the funding statuses = %v, want the native asset's, not counted", statuses)
	}
	address := asConsole(t, f.db, consoleSQL(t, "api/receive.ts", "RECEIVE_ADDRESS_SQL"), f.blockchainID)
	if len(address) != 1 || address[0]["address"] != treasury {
		t.Errorf("the treasury's address = %v, want %s", address, treasury)
	}
}

func TestTheConsoleSumsTheQueueOfAnAssetThatWaitsForTreasuryFunds(t *testing.T) {
	t.Cleanup(startPostgres(t))
	f := seedLiveFixture(t)
	codes := consoleStrings(t, "api/overview.ts", "TREASURY_FUNDS_CODES")
	if len(codes) != 3 {
		t.Fatalf("premise: the console names %v as the treasury funds waits", codes)
	}
	queued := consoleSQL(t, "api/overview.ts", "QUEUED_SQL")
	// One text[] parameter, as node-postgres sends a JavaScript array; gorm would spread a slice into a list.
	array := "{" + strings.Join(codes, ",") + "}"
	waits := f.queueWithdrawal(t, f.db)
	write(t, f.db, 1, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount,
			destination_type, destination_address, fee_policy, status, next_attempt_at, requested_by
		) VALUES (?, ?, ?, 1, 'treasury', 2.500001, '2.500001', 'address', 'TConsoLiveTestPayoutDestination123',
		          'normal', 'queued', clock_timestamp(), 'console-receive-test')`, uuid.New(), f.blockchainID, f.assetID)
	// Past the queue: its amount is held already, so the payable has taken it off.
	f.signingWithdrawal(t, "console-receive-test")

	if rows := asConsole(t, f.db, queued, array); len(rows) != 0 {
		t.Fatalf("a queue no payout of which waits for funds is short of %v", rows)
	}
	for _, code := range codes {
		mustExec(t, f.db, `UPDATE withdrawals SET last_error = ?, last_error_at = clock_timestamp() WHERE id = ?`, code, waits)
		rows := asConsole(t, f.db, queued, array)
		if len(rows) != 1 || rows[0]["queued"] != "3.500001" || fmt.Sprint(rows[0]["queued_count"]) != "2" ||
			rows[0]["chain_asset_id"] != f.assetID.String() {
			t.Errorf("%s: the queue = %v, want both queued payouts, 3.500001 in 2", code, rows)
		}
	}
	mustExec(t, f.db, `UPDATE withdrawals SET last_error = 'rpc_estimate_failed' WHERE id = ?`, waits)
	if rows := asConsole(t, f.db, queued, array); len(rows) != 0 {
		t.Errorf("a queue waiting for the node is short of treasury funds: %v", rows)
	}

	// Home's attention list now carries each payout's last error.
	var columns []string
	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		rows, err := console.Raw(consoleSQL(t, "api/overview.ts", "ATTENTION_SQL")).Rows()
		if err != nil {
			t.Fatalf("Home's attention list as fiatless_admin: %v", err)
		}
		defer rows.Close()
		if columns, err = rows.Columns(); err != nil {
			t.Fatal(err)
		}
	})
	if !slices.Contains(columns, "last_error") {
		t.Errorf("Home's attention columns = %v, want last_error", columns)
	}
}

// The seeded roles as the console's start writes them, each signed in over real HTTP: the observer is refused, the
// merchant and the operator get the treasury's address, and each address shown leaves exactly one audit row.
func TestTheReceiveDoorAnswersEachSeededRoleOverHTTP(t *testing.T) {
	consoleNodeBin(t)
	t.Cleanup(startPostgres(t))
	treasury := "tb1qreceiveprobetreasury0000000000000000000"
	f := seedBalanceFixture(t, "bip122", "00000008819873e925422c1f", treasury)
	var coinID uuid.UUID
	if err := f.db.Raw(`SELECT coin_id FROM chain_assets WHERE id = ?`, f.assetID).Row().Scan(&coinID); err != nil {
		t.Fatal(err)
	}

	type reply struct {
		Status int
		Body   map[string]any
	}
	type answers struct{ Options, Incoming reply }
	var result struct {
		Boot struct {
			Created []string
			Failed  []any
		}
		Observer, Merchant, Operator answers
		Audits                       []map[string]any
		BackendCalls                 []string
	}
	output := runConsoleScript(t, f.db, "receive.e2e.ts", "PROBE_RESULT", "PROBE_NETWORK_ID="+f.blockchainID.String(),
		"PROBE_ASSET_ID="+f.assetID.String(), "PROBE_COIN_ID="+coinID.String())
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.Boot.Created, []string{"merchant", "observer", "operator"}) || len(result.Boot.Failed) != 0 {
		t.Fatalf("premise: the start seeded %+v, want the three roles", result.Boot)
	}
	const denied = "Your role does not hold custom:treasury.receive"
	for route, answer := range map[string]reply{"options": result.Observer.Options, "incoming": result.Observer.Incoming} {
		if answer.Status != 403 || answer.Body["error"] != denied {
			t.Errorf("the observer's %s = %+v, want 403 for the missing key", route, answer)
		}
	}
	for role, answer := range map[string]answers{"merchant": result.Merchant, "operator": result.Operator} {
		address, _ := answer.Options.Body["address"].(map[string]any)
		if answer.Options.Status != 200 || address["address"] != treasury || address["network_id"] != f.blockchainID.String() {
			t.Errorf("the %s's options = %+v, want the treasury's address in one call", role, answer.Options)
		}
		if answer.Incoming.Status != 200 {
			t.Errorf("the %s's incoming = %+v, want 200", role, answer.Incoming)
		}
	}
	var actors []string
	for _, audit := range result.Audits {
		actors = append(actors, fmt.Sprint(audit["actor_id"]))
		if audit["target_type"] != "blockchain" || audit["target_id"] != f.blockchainID.String() {
			t.Errorf("a reveal's audit row names %v %v, want the network", audit["target_type"], audit["target_id"])
		}
		if encoded, _ := json.Marshal(audit); strings.Contains(string(encoded), treasury) {
			t.Errorf("a reveal's audit row holds the address it guards: %s", encoded)
		}
	}
	if !slices.Equal(actors, []string{"merchant@example.com", "operator@example.com"}) {
		t.Errorf("the reveals' audit rows name %v, want one each for the merchant and the operator", actors)
	}
	for _, call := range result.BackendCalls {
		if !strings.HasPrefix(call, "/api/v1/assets?state=active&limit=100") {
			t.Errorf("the console asked the backend for %s", call)
		}
	}
}

func TestTheConsoleReadsTheTreasuryHoldingsItCanProve(t *testing.T) {
	t.Cleanup(startPostgres(t))
	treasury, deposit := "TConsoleReceiveTreasuryAddress0003", "TConsoleReceiveDepositAddress00003"
	f := seedPaymentFixture(t, "tron", "2b6653dc", treasury, deposit)
	readings := consoleSQL(t, "api/holdings.ts", "HOLDINGS_SQL")
	moves := consoleSQL(t, "api/holdings.ts", "HOLDING_MOVES_SQL")
	mustExec(t, f.db, `
		INSERT INTO treasury_custody (blockchain_id, chain_asset_id, position, block_hash, source, treasury_balance, read_at)
		VALUES (?, ?, 1000, 'reading-block', 'node', 100.000000, now())`, f.blockchainID, f.assetID)

	// No movement yet: the treasury's own walk decides, and it is pending.
	reading := asConsole(t, f.db, readings)
	if len(reading) != 1 || reading[0]["amount"] != "100.000000" || reading[0]["history_complete"] != false {
		t.Fatalf("the reading = %v, want the custody figure, its history not whole", reading)
	}
	mustExec(t, f.db, `UPDATE wallet_meta SET history_sync_status = 'completed', history_sync_completed_at = now()
		WHERE blockchain_id = ?`, f.blockchainID)
	if reading = asConsole(t, f.db, readings); reading[0]["history_complete"] != true {
		t.Fatalf("a completed walk with no movement reads %v, want whole", reading)
	}

	start := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -28)
	day := func(offset int) *time.Time { at := start.AddDate(0, 0, offset).Add(6 * time.Hour); return &at }
	f.place(t, f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", treasury, "20"), 900, day(1))
	f.place(t, f.effect(t, "confirmed", "canonical", "confirmed", "fee", treasury, "-5"), 901, day(1))
	// In a block the reading holds, though not confirmed yet: the reading counts it.
	f.place(t, f.effect(t, "confirming", "canonical", "provisional", "balance_delta", treasury, "2"), 990, day(3))
	// After the reading's block, before the window, and another wallet's: none moves the treasury's series.
	f.place(t, f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", treasury, "3000"), 1100, day(2))
	f.place(t, f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", treasury, "400000"), 100, day(-1))
	f.place(t, f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", deposit, "50000"), 950, day(2))

	series := func() []string {
		var got []string
		for _, row := range asConsole(t, f.db, moves, start) {
			got = append(got, fmt.Sprintf("%v %v", row["day"], row["amount"]))
		}
		sort.Strings(got)
		return got
	}
	want := []string{start.AddDate(0, 0, 1).Format(time.DateOnly) + " 15", start.AddDate(0, 0, 3).Format(time.DateOnly) + " 2"}
	if got := series(); !slices.Equal(got, want) {
		t.Errorf("the treasury's movements by day = %v\nwant                              %v", got, want)
	}
	if reading = asConsole(t, f.db, readings); reading[0]["history_complete"] != true {
		t.Errorf("a whole history with movements reads %v", reading)
	}

	// A movement with no time cannot be placed in a day: its asset proves nothing.
	f.place(t, f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", treasury, "7"), 995, nil)
	if got := series(); !slices.Contains(got, "<nil> 7") {
		t.Errorf("a timeless movement in the reading's blocks is not answered unplaced: %v", got)
	}

	// The walk failing again leaves the series unprovable.
	mustExec(t, f.db, `UPDATE wallet_meta SET history_sync_status = 'failed', history_sync_completed_at = NULL,
		history_sync_failure_code = 'history_tron_coverage_incomplete', history_sync_failure_message = 'test',
		history_sync_failure_retryable = false WHERE blockchain_id = ?`, f.blockchainID)
	if reading = asConsole(t, f.db, readings); reading[0]["history_complete"] != false {
		t.Errorf("an incomplete history reads %v, want not whole", reading)
	}
}
