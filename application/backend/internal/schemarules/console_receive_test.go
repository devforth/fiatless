package schemarules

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

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The console's reads for topping up the treasury, its payout shortfall and its holdings, run as the console's role on
// a real schema: the TypeScript suite fakes the database, so only here do the grants, the columns and the rules meet.

// Every string an `export const name = [...]` array literal holds in the console's source file.
func consoleStrings(t *testing.T, file, name string) []string {
	t.Helper()
	source, err := os.ReadFile("../../../frontend/admin-app/src/" + file)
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

func TestTheConsoleReadsWhereToTopUpAsItsOwnRole(t *testing.T) {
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
			id, blockchain_id, chain_asset_id, amount,
			destination_type, destination_address, fee_policy, status, next_attempt_at, requested_by, external_id
		) VALUES (?, ?, ?, 2.500001, 'address', 'TConsoLiveTestPayoutDestination123',
		          'normal', 'queued', clock_timestamp(), 'console-receive-test', gen_random_uuid()::text)`, uuid.New(), f.blockchainID, f.assetID)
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
// merchant and the operator get the treasury's address from a POST, and each address shown leaves exactly one audit
// row, as each sign-in does. A GET with the same coin lists only: a link or a chart sends one with the viewer's session
// and no click.
func TestTheReceiveDoorAnswersEachSeededRoleOverHTTP(t *testing.T) {
	consoleNodeBin(t)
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
	type answers struct{ Options, Address reply }
	var result struct {
		Boot struct {
			Created []string
			Failed  []any
		}
		Observer, Merchant, Operator answers
		Audits                       []map[string]any
		SignIns                      []struct {
			ActorID string `json:"actor_id"`
			Own     bool
		}
		BackendCalls []string
	}
	output := runConsoleScript(t, f.db, "receive.e2e.ts", "PROBE_RESULT", "PROBE_NETWORK_ID="+f.blockchainID.String(),
		"PROBE_ASSET_ID="+f.assetID.String(), "PROBE_COIN_ID="+coinID.String())
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.Boot.Created, []string{"merchant", "observer", "operator", "approver"}) || len(result.Boot.Failed) != 0 {
		t.Fatalf("premise: the start seeded %+v, want the four roles", result.Boot)
	}
	const denied = "Your role does not hold custom:treasury.receive"
	for _, answer := range []reply{result.Observer.Options, result.Observer.Address} {
		if answer.Status != 403 || answer.Body["error"] != denied {
			t.Errorf("the observer's answer = %+v, want 403 for the missing key", answer)
		}
	}
	for role, answer := range map[string]answers{"merchant": result.Merchant, "operator": result.Operator} {
		if _, shown := answer.Options.Body["address"]; answer.Options.Status != 200 || shown {
			t.Errorf("the %s's GET of the options = %+v, want the list alone", role, answer.Options)
		}
		address, _ := answer.Address.Body["address"].(map[string]any)
		if answer.Address.Status != 200 || address["address"] != treasury || address["network_id"] != f.blockchainID.String() {
			t.Errorf("the %s's reveal = %+v, want the treasury's address", role, answer.Address)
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
	var signedIn []string
	for _, row := range result.SignIns {
		if !row.Own {
			t.Errorf("%s's sign-in row names another account's id", row.ActorID)
		}
		signedIn = append(signedIn, row.ActorID)
	}
	if want := []string{"observer@example.com", "merchant@example.com", "operator@example.com"}; !slices.Equal(signedIn, want) {
		t.Errorf("the sign-ins' audit rows name %v, want %v", signedIn, want)
	}
	// The backend says only which assets run here; their names and states are the console's own reads.
	if len(result.BackendCalls) == 0 {
		t.Error("the console never asked the backend which assets run here")
	}
	for _, call := range result.BackendCalls {
		if call != "/api/v1/assets?limit=100" {
			t.Errorf("the console asked the backend for %s", call)
		}
	}
}

// A treasury holding 100 at block 1000, its network scanned by a live stream provisioned an hour before the window.
type holdingsFixture struct {
	*paymentFixture
	treasury, deposit string
	checkpoint        uuid.UUID
	start             time.Time
	readings, moves   string
}

func seedHoldingsFixture(t *testing.T) holdingsFixture {
	t.Helper()
	h := holdingsFixture{treasury: "TConsoleReceiveTreasuryAddress0003", deposit: "TConsoleReceiveDepositAddress00003",
		checkpoint: uuid.New(), start: time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -28),
		readings: consoleSQL(t, "api/holdings.ts", "HOLDINGS_SQL"), moves: consoleSQL(t, "api/holdings.ts", "HOLDING_MOVES_SQL")}
	h.paymentFixture = seedPaymentFixture(t, "tron", "2b6653dc", h.treasury, h.deposit)
	mustExec(t, h.db, `
		INSERT INTO treasury_custody (blockchain_id, chain_asset_id, position, block_hash, source, treasury_balance, read_at)
		VALUES (?, ?, 1000, 'reading-block', 'node', 100.000000, now())`, h.blockchainID, h.assetID)
	return h
}

func (h holdingsFixture) provision(t *testing.T) {
	t.Helper()
	mustExec(t, h.db, `
		INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, next_position, allowlist_revision, created_at)
		VALUES (?, ?, 'live:tron:canonical:v1', 1001, 1, ?)`, h.checkpoint, h.blockchainID, h.start.Add(-time.Hour))
}

func (h holdingsFixture) covered(t *testing.T) any {
	t.Helper()
	// $1 twice: the helper binds each placeholder in turn.
	rows := asConsole(t, h.db, h.readings, h.start, h.start)
	if len(rows) != 1 || rows[0]["amount"] != "100.000000" {
		t.Fatalf("the reading = %v, want the custody figure", rows)
	}
	return rows[0]["covered"]
}

// An operator door moved the scanner over blocks at that time (audit rows are append-only).
func (h holdingsFixture) passed(t *testing.T, action string, at time.Time) {
	t.Helper()
	mustExec(t, h.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'admin_user', 'operator', ?, 'chain_sync_checkpoint', ?, ?)`, uuid.New(), action, h.checkpoint.String(), at)
}

// CHART-PROVABLE: the window needs only its own movements, so a treasury whose walk never completes (an EVM treasury
// that has paid out) still charts while the live scanner covered it the whole window, and never across a halt or a
// passed block.
func TestTheConsoleChartsATreasuryTheScannerCoveredThroughTheWindow(t *testing.T) {
	h := seedHoldingsFixture(t)
	// No live scanner on this network: nothing kept the window's movements.
	if got := h.covered(t); got != false {
		t.Fatalf("a network with no live scanner is covered = %v", got)
	}
	h.provision(t)
	// The treasury's own walk is still pending: the window is provable all the same.
	if got := h.covered(t); got != true {
		t.Fatalf("a scanner tracking the treasury since before the window and past the reading is covered = %v", got)
	}
	for _, gap := range []struct{ why, open, close string }{
		{"provisioned inside the window",
			`UPDATE chain_sync_checkpoints SET created_at = created_at + interval '2 hours' WHERE id = ?`,
			`UPDATE chain_sync_checkpoints SET created_at = created_at - interval '2 hours' WHERE id = ?`},
		{"not yet past the reading's block",
			`UPDATE chain_sync_checkpoints SET next_position = 1000 WHERE id = ?`,
			`UPDATE chain_sync_checkpoints SET next_position = 1001 WHERE id = ?`},
		{"halted",
			`UPDATE chain_sync_checkpoints SET halted_at = now(), halt_reason = 'decode_error' WHERE id = ?`,
			`UPDATE chain_sync_checkpoints SET halted_at = NULL, halt_reason = NULL WHERE id = ?`},
	} {
		mustExec(t, h.db, gap.open, h.checkpoint)
		if got := h.covered(t); got != false {
			t.Errorf("a scanner %s is covered = %v", gap.why, got)
		}
		mustExec(t, h.db, gap.close, h.checkpoint)
		if got := h.covered(t); got != true {
			t.Fatalf("after %s ends: covered = %v (the fixture did not reopen)", gap.why, got)
		}
	}
	// A young install: its scanner started inside the window, so only the treasury's whole walk proves the rest, and
	// never across a halt.
	mustExec(t, h.db, `UPDATE chain_sync_checkpoints SET created_at = now() - interval '1 day' WHERE id = ?`, h.checkpoint)
	if got := h.covered(t); got != false {
		t.Fatalf("a scanner a day old with the walk pending is covered = %v", got)
	}
	mustExec(t, h.db, `UPDATE wallet_meta SET history_sync_status = 'completed', history_sync_completed_at = now()
		WHERE blockchain_id = ?`, h.blockchainID)
	if got := h.covered(t); got != true {
		t.Fatalf("a scanner a day old after a whole walk is covered = %v", got)
	}
	mustExec(t, h.db, `UPDATE chain_sync_checkpoints SET halted_at = now(), halt_reason = 'decode_error' WHERE id = ?`,
		h.checkpoint)
	if got := h.covered(t); got != false {
		t.Errorf("a whole walk covered a halted scanner: %v", got)
	}
	mustExec(t, h.db, `UPDATE chain_sync_checkpoints SET halted_at = NULL, halt_reason = NULL, created_at = ? WHERE id = ?`,
		h.start.Add(-time.Hour), h.checkpoint)
	// Before the window, a pass or a re-anchor moved over blocks the window does not hold.
	h.passed(t, "chain_sync_checkpoint.pass_untraceable", h.start.Add(-24*time.Hour))
	h.passed(t, "chain_sync_checkpoint.reanchor", h.start.Add(-time.Minute))
	if got := h.covered(t); got != true {
		t.Fatalf("a pass before the window broke its coverage: %v", got)
	}

	day := func(offset int) *time.Time { at := h.start.AddDate(0, 0, offset).Add(6 * time.Hour); return &at }
	h.place(t, h.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", h.treasury, "20"), 900, day(1))
	h.place(t, h.effect(t, "confirmed", "canonical", "confirmed", "fee", h.treasury, "-5"), 901, day(1))
	// In a block the reading holds, though not confirmed yet: the reading counts it.
	h.place(t, h.effect(t, "confirming", "canonical", "provisional", "balance_delta", h.treasury, "2"), 990, day(3))
	// After the reading's block, before the window, and another wallet's: none moves the treasury's series.
	h.place(t, h.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", h.treasury, "3000"), 1100, day(2))
	h.place(t, h.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", h.treasury, "400000"), 100, day(-1))
	h.place(t, h.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", h.deposit, "50000"), 950, day(2))

	series := func() []string {
		var got []string
		for _, row := range asConsole(t, h.db, h.moves, h.start) {
			got = append(got, fmt.Sprintf("%v %v", row["day"], row["amount"]))
		}
		sort.Strings(got)
		return got
	}
	want := []string{h.start.AddDate(0, 0, 1).Format(time.DateOnly) + " 15", h.start.AddDate(0, 0, 3).Format(time.DateOnly) + " 2"}
	if got := series(); !slices.Equal(got, want) {
		t.Errorf("the treasury's movements by day = %v\nwant                              %v", got, want)
	}

	// A movement with no time cannot be placed in a day: its asset proves nothing.
	h.place(t, h.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", h.treasury, "7"), 995, nil)
	if got := series(); !slices.Contains(got, "<nil> 7") {
		t.Errorf("a timeless movement in the reading's blocks is not answered unplaced: %v", got)
	}
}

// The console's own role reads what a scanner waits on, a big position whole and no error text beside it.
func TestTheConsoleReadsATransactionItsScannerCannotRead(t *testing.T) {
	h := seedHoldingsFixture(t)
	h.provision(t)
	mustExec(t, h.db, `UPDATE chain_sync_checkpoints SET next_position = 9007199254740993,
		last_error = 'tron_contract_unreadable' WHERE id = ?`, h.checkpoint)
	mustExec(t, h.db, `INSERT INTO unreadable_transactions (blockchain_id, block_hash, tx_hash, block_position, signers,
			sender)
		VALUES (?, 'b10c', '7c', 9007199254740993, '{}', 'a-stranger'), (?, 'b10c', '7d', 9007199254740993, '{}', NULL)`,
		h.blockchainID, h.blockchainID)
	rows := asConsole(t, h.db, consoleSQL(t, "api/networks.ts", "UNREADABLE_SQL"))
	named := func(transaction string, ours any) map[string]any {
		return map[string]any{"blockchain_id": h.blockchainID.String(), "position": "9007199254740993", "block": "b10c",
			"transaction": transaction, "ours": ours}
	}
	if want := []map[string]any{named("7c", false), named("7d", nil)}; fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("the console reads %v, want %v", rows, want)
	}
}

// A block passed untraced, a transaction skipped, or a gap re-anchored over, inside the window may hold a movement
// nothing kept.
func TestTheConsoleChartsNoTreasuryAcrossABlockTheScannerPassed(t *testing.T) {
	for _, action := range []string{"chain_sync_checkpoint.pass_untraceable", "chain_sync_checkpoint.reanchor",
		"chain_sync_checkpoint.skip_unreadable"} {
		t.Run(action, func(t *testing.T) {
			h := seedHoldingsFixture(t)
			h.provision(t)
			h.passed(t, action, h.start.AddDate(0, 0, 3))
			if got := h.covered(t); got != false {
				t.Errorf("a %s inside the window is covered = %v", action, got)
			}
		})
	}
}
