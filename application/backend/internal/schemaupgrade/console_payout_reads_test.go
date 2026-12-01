package schemaupgrade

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

	"fiatless/internal/testutil"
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
				id, blockchain_id, chain_asset_id, allowlist_revision, kind, source_wallet_id, source_address,
				max_fee_atomic, external_id, amount, raw_amount, destination_type, destination_address, fee_policy,
				status, next_attempt_at, last_error, last_error_at, chain_transaction_id, tx_hash, broadcast_at,
				failure_code, failure_message, failure_retryable, completed_at, requested_by, created_at, updated_at)
			SELECT ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 1, '1', 'address', ?, 'normal', ?,
			       CASE WHEN ? = 'queued' THEN stamp.created END, NULLIF(?, ''),
			       CASE WHEN ? <> '' THEN stamp.created END,
			       landed.id, landed.tx_hash, CASE WHEN landed.id IS NOT NULL THEN stamp.created END,
			       CASE WHEN ? = 'failed' THEN 'console_reads_test' END,
			       CASE WHEN ? = 'failed' THEN 'console payout reads test' END,
			       CASE WHEN ? = 'failed' THEN false END,
			       CASE WHEN ? IN ('failed', 'confirmed') THEN now() END,
			       'console payout reads test', stamp.created, now()
			  FROM stamp LEFT JOIN chain_transactions AS landed ON landed.id = ?`,
			createdAgo.Seconds(), id, f.blockchainID, f.assetID, f.revision, kind, wallet, source, maxFee, reference,
			destination, status, status, lastError, lastError, status, status, status, status, landed)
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
	mustExec(t, f.db, `INSERT INTO outbound_fee_limit_holds (blockchain_id, chain_asset_id, withdrawal_id, held_until)
		VALUES (?, ?, ?, now() + interval '10 minutes')`, f.blockchainID, f.assetID, of["payout"]["queued"])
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
		{"the Payouts list's fee-limit hold", "resources/withdrawals.ts", "HELD_SQL", []any{array}, "withdrawal_id",
			[]string{of["payout"]["queued"]}},
	} {
		rows := caseRead(t, f.db, consoleSQL(t, read.file, read.constant), read.args...)
		if got := readIDs(rows, read.column); !slices.Equal(got, read.want) {
			t.Errorf("%s (%s) read %v, want %v", read.name, read.constant, got, read.want)
		}
	}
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
				id, blockchain_id, chain_asset_id, allowlist_revision, kind, source_wallet_id, source_address,
				max_fee_atomic, amount, raw_amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, failure_code, failure_message, failure_retryable, completed_at, requested_by,
				created_at, updated_at)
			SELECT gen_random_uuid(), ?, ?, ?, 'sweep', ?, ?, 1, 1, '1', 'address', ?, 'normal', 'failed', NULL,
			       'sweep_stale', 'console payout scale test', false, now(), 'console payout scale test',
			       now() - interval '1 minute', now()
			  FROM generate_series(1, ?)`,
			f.blockchainID, f.assetID, f.revision, f.depositID, f.depositAddress, f.walletAddress, moves)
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
		read := read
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
				if walked := withdrawalsWalked(t, plan); walked > budget {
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

// Every withdrawals row a plan's nodes fetched, kept or filtered out, per loop.
func withdrawalsWalked(t *testing.T, plan string) int64 {
	t.Helper()
	var nodes []map[string]any
	if err := json.Unmarshal([]byte(plan), &nodes); err != nil || len(nodes) != 1 {
		t.Fatalf("decode the plan: %v\n%s", err, plan)
	}
	var walked float64
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		if node["Relation Name"] == "withdrawals" {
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
