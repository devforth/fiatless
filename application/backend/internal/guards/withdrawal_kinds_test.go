package guards

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A payout, a sweep and a gas top-up share the withdrawals table, and only a payout is a merchant's. Every statement
// that reads or writes withdrawals is pinned below per file, with the kind decision its file makes: a new one fails
// here until it decides. A merchant's reader names kind = 'payout' (payoutReaders), a total labels its kind
// (kindTotals), and a lane's own row says in its pin why it needs neither. Every outbox writer is pinned too: a
// withdrawal's event is a payout's only.

// SQL naming the table, or a gorm Table("withdrawals AS withdrawal").
var withdrawalsStatement = regexp.MustCompile(
	`(?i)\b(?:from|join|update|into)\s+(?:public\.)?withdrawals\b|^withdrawals(?: AS \w+)?$`)

var outboxInsert = regexp.MustCompile(`(?i)\binsert\s+into\s+(?:public\.)?outbox_events\b`)

var (
	payoutOnly = regexp.MustCompile(`\bkind\s*=\s*'payout'`)
	namesKind  = regexp.MustCompile(`\bkind\b`)
)

var (
	// Statements per production Go file: a SQL literal, or a gorm read or write of models.Withdrawal.
	withdrawalsStatements = map[string]int{
		// Bitcoin's: the planner plans no Bitcoin sweep, as its consolidation is a run.
		"internal/bitcoinoutbound/attention.go":  2,
		"internal/bitcoinoutbound/broadcast.go":  4,
		"internal/bitcoinoutbound/gate.go":       4,
		"internal/bitcoinoutbound/settlement.go": 4,
		"internal/bitcoinoutbound/store.go":      1,
		"internal/ops/spent_payout.go":           4,

		// By kind: an instance's claim (ClaimedKinds), the treasury's gates, the links, the planner and their reads.
		"internal/confirmationworker/outbound_link.go":      2,
		"internal/confirmationworker/outbound_reorg.go":     3, // the event's payload: a payout's, its caller decides
		"internal/confirmationworker/treasury.go":           1,
		"internal/evmoutbound/canonical_checkpoint_gate.go": 1,
		"internal/evmoutbound/nonce_drift.go":               1,
		"internal/evmoutbound/store.go":                     9,
		"internal/evmoutbound/sweep.go":                     3,
		"internal/evmoutbound/treasury.go":                  4,
		"internal/ops/sweep_reads.go":                       2, // the sweep list and the last sweep: internal moves alone
		"internal/outbound/claim.go":                        6,
		"internal/outbound/gas_top_up.go":                   2, // a sweep's own top-up, and the sweep that waits on one
		"internal/outbound/prepare.go":                      2,
		"internal/outbound/recovered.go":                    3,
		"internal/outbound/settlement.go":                   9, // and the inclusion link: every kind its lane signed
		"internal/solanaoutbound/treasury.go":               5,
		"internal/sqlfrag/sqlfrag.go":                       4, // a hold's own row; any kind is ours; the gauge's sweeps
		"internal/sweeps/enrol.go":                          2,
		"internal/sweeps/planner.go":                        3,
		"internal/tronoutbound/sweep.go":                    1,
		"internal/tronoutbound/treasury.go":                 3,
		"internal/treasurycustody/overview.go":              1, // the holds the treasury pays, by payer (treasuryPaysHold)
		"internal/xrploutbound/sweep_lane.go":               1, // a due sweep of the instance's own kinds

		// Every kind its lane signs, by its lease, intent or case: recovery, reconciliation, adoption, settlement.
		"internal/confirmationworker/outbound_reorg_outcome.go": 2, // announced again only once announced
		"internal/evmoutbound/broadcast.go":                     2,
		"internal/evmoutbound/consumed_payout.go":               1,
		"internal/evmoutbound/evicted_broadcast.go":             2,
		"internal/evmoutbound/landed_adoption.go":               1,
		"internal/evmoutbound/prepare.go":                       3,
		"internal/evmoutbound/reconciliation.go":                2,
		"internal/evmoutbound/reconciliation_observed.go":       1,
		"internal/evmoutbound/reconciliation_rebroadcast.go":    2,
		"internal/evmoutbound/recovery.go":                      1,
		"internal/evmoutbound/settlement.go":                    3,
		"internal/evmoutbound/unsigned_recovery.go":             2,
		"internal/outbound/broadcast.go":                        2,
		"internal/outbound/recovery.go":                         2,
		"internal/outbound/stranded_claim.go":                   2,
		"internal/solanaoutbound/worker.go":                     2,
		"internal/tronoutbound/broadcast.go":                    2,
		"internal/withdrawalreaper/reaper.go":                   1,
		"internal/xrploutbound/reserve.go":                      7,
		"internal/xrploutbound/worker.go":                       5,

		// An operator's door on the row it names.
		"internal/ops/consumed_payout.go": 2,
		"internal/ops/fail_payout.go":     2,
		"internal/ops/payout_approval.go": 3, // a payout that waits for approval: the lock names kind = 'payout'
		"internal/ops/nonce_gap_fill.go":  1,
		"internal/ops/reorg_case.go":      2, // a failure announced again only once announced
		"internal/ops/repeated_payout.go": 1,
		"internal/ops/settle_payout.go":   1,
		// Payouts off waits for every send of the asset being signed but a sweep: a gas top-up re-reads it too.
		"internal/ops/assets.go": 1,
		// What starting a halted network over removes, payouts and sweeps apart (kindTotals).
		"internal/routes/publicapi/treasury_binding.go": 1,

		// Every kind: the send hold and a restore's recovery hold every send.
		"internal/ops/payout_send_hold.go": 1,
		// A Tron plan check waits out any send of the network, a sweep leg's too.
		"internal/app/chains/tron_read_mode.go": 1,
		"internal/ops/recovery.go":              6,
		"internal/ops/recovery_cli.go":          1,

		// A merchant's (payoutReaders; an external_id names a payout alone, ck_withdrawals_kind_shape) and totals
		// (kindTotals); the custody check reads the kept payout landings and settlement postings, a payout's alone.
		"internal/repositories/external_api.go":    5,
		"internal/repositories/payout_approval.go": 2,
		"internal/server/metrics.go":               3,
		"internal/server/metrics_approval.go":      3,
		"internal/server/metrics_money.go":         8,
		"internal/treasurycustody/evaluate.go":     2,

		// Test support.
		"internal/testutil/custody_totals.go":   2,
		"internal/testutil/outbound.go":         5,
		"internal/testutil/payout_transfer.go":  1,
		"internal/testutil/webhook_order.go":    2,
		"internal/testutil/withdrawal_kinds.go": 2, // every kind, as the schema's tests write them
	}

	// A merchant's readers: each names kind = 'payout'.
	payoutReaders = []struct{ file, holder string }{
		{"internal/repositories/external_api.go", "payoutsQuery"},
		{"internal/repositories/external_api.go", "SQLExternalAPIStore.loadTransactionAmounts"},
		{"internal/server/metrics_money.go", "stalledLanes"},
		// The payout approval's limits and its alerts: a sweep or a gas top-up never counts.
		{"internal/repositories/payout_approval.go", "payoutLimitWindowSQL"},
		// The recent prices a payout of the coin was valued at: a merchant's payouts alone.
		{"internal/repositories/payout_approval.go", "payoutPriceGuardSQL"},
		{"internal/server/metrics_approval.go", "payoutApprovalMetricsSQL"},
		{"internal/server/metrics_approval.go", "payoutApprovalsSQL"},
		{"internal/server/metrics_approval.go", "payoutsAwaitingApprovalSQL"},
		{"internal/ops/payout_approval.go", "DecidePayout"},
	}

	// Totals: each statement names the kind it counts.
	kindTotals = []struct{ file, holder string }{
		{"internal/server/metrics.go", "withdrawalsOverTheFeeLimitSQL"},
		{"internal/server/metrics.go", "metricsStateQueries"},
		{"internal/server/metrics_money.go", "unlandedPayoutsQuery"},
		{"internal/sqlfrag/sqlfrag.go", "SweepsWaitingForNativeFunds"},
		{"internal/routes/publicapi/treasury_binding.go", "TreasuryBindingHandler.startOverPreview"},
	}

	// Outbox rows written from production Go, per file: the aggregate, and what keeps an internal move's out.
	outboxWriters = map[string]int{
		"internal/confirmationworker/outbound_reorg.go":         2, // payout.reorg_*: the caller returns first
		"internal/confirmationworker/outbound_reorg_outcome.go": 1, // payout.*: the caller returns first
		"internal/confirmationworker/processor.go":              1, // transaction.*: a payment's alone, by its credits
		"internal/depositrecon/recon.go":                        1, // wallet.deposit_credited and wallet.deposit_credit_reversed
		"internal/ops/reorg_case.go":                            1, // payout.failed again only once announced
		"internal/repositories/webhook_deliveries.go":           1, // an endpoint's test event
		"internal/testutil/webhook_fixture.go":                  1, // test support: an event over a random aggregate
	}

	// The console's statements per source file, an AdminForth resource over the table counted as one.
	consoleWithdrawalsStatements = map[string]int{
		"api/networks.ts":          1,
		"api/overview.ts":          5, // and LATEST_TREASURY_SQL: no send of ours, of any kind, is an outside one
		"api/withdrawals.ts":       1,
		"menuBadges.ts":            1,
		"resources/withdrawals.ts": 5, // the resource reads payouts alone (payoutsOnly), MOVE_KIND_SQL internal moves
	}

	consolePayoutReaders = []struct{ file, constant string }{
		{"api/networks.ts", "FLOW_SQL"},
		{"api/overview.ts", "ATTENTION_SQL"},
		{"api/overview.ts", "APPROVAL_SQL"},
		{"api/overview.ts", "QUEUED_SQL"},
		{"api/overview.ts", "LATEST_PAYOUTS_SQL"},
		{"api/withdrawals.ts", "PAYOUT_SQL"},
		{"menuBadges.ts", "FAILED_PAYOUTS_SQL"},
		{"resources/withdrawals.ts", "EVIDENCE_SQL"},
		{"resources/withdrawals.ts", "HELD_SQL"},
		{"resources/withdrawals.ts", "TREASURY_SHORT_SQL"},
	}
)

type withdrawalsSite struct {
	statements, outbox int
	// By holder, a function (Type.Name for a method) or a top-level value: every string literal, and those that
	// name the table.
	texts, tables map[string][]string
}

// The declaration's name in a file: a function, Type.Method, or a top-level value's first name.
func holderOf(decl ast.Decl) string {
	switch decl := decl.(type) {
	case *ast.FuncDecl:
		if decl.Recv != nil && len(decl.Recv.List) == 1 {
			receiver := decl.Recv.List[0].Type
			if star, ok := receiver.(*ast.StarExpr); ok {
				receiver = star.X
			}
			if named, ok := receiver.(*ast.Ident); ok {
				return named.Name + "." + decl.Name.Name
			}
		}
		return decl.Name.Name
	case *ast.GenDecl:
		for _, spec := range decl.Specs {
			if value, ok := spec.(*ast.ValueSpec); ok && len(value.Names) > 0 {
				return value.Names[0].Name
			}
		}
	}
	return ""
}

// models.Withdrawal or models.OutboxEvent, however wrapped (a pointer, a slice).
func modelType(expr ast.Expr) string {
	for {
		switch wrapped := expr.(type) {
		case *ast.StarExpr:
			expr = wrapped.X
			continue
		case *ast.ArrayType:
			expr = wrapped.Elt
			continue
		case *ast.SelectorExpr:
			if pkg, ok := wrapped.X.(*ast.Ident); ok && pkg.Name == "models" {
				return wrapped.Sel.Name
			}
		}
		return ""
	}
}

func scanWithdrawalsSites(t *testing.T, path string) withdrawalsSite {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	site := withdrawalsSite{texts: map[string][]string{}, tables: map[string][]string{}}
	for _, decl := range file.Decls {
		holder := holderOf(decl)
		ast.Inspect(decl, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.BasicLit:
				if node.Kind != token.STRING {
					break
				}
				text, err := strconv.Unquote(node.Value)
				if err != nil {
					t.Fatalf("%s: unquote %s: %v", path, node.Value, err)
				}
				site.texts[holder] = append(site.texts[holder], text)
				if withdrawalsStatement.MatchString(text) {
					site.statements++
					site.tables[holder] = append(site.tables[holder], text)
				}
				if outboxInsert.MatchString(text) {
					site.outbox++
				}
			case *ast.CompositeLit:
				switch modelType(node.Type) {
				case "Withdrawal":
					site.statements++
				case "OutboxEvent":
					site.outbox++
				}
			case *ast.ValueSpec:
				// A variable gorm reads into: var withdrawal models.Withdrawal.
				if modelType(node.Type) == "Withdrawal" {
					site.statements++
				}
			}
			return true
		})
	}
	return site
}

func requireWithdrawalsPinned(t *testing.T, kind string, pinned, found map[string]int, hint string) {
	t.Helper()
	var drift []string
	for name, count := range found {
		if was, ok := pinned[name]; !ok {
			drift = append(drift, fmt.Sprintf("\t%q: %d, // not listed", name, count))
		} else if was != count {
			drift = append(drift, fmt.Sprintf("\t%q: %d, // was %d", name, count, was))
		}
	}
	for name, count := range pinned {
		if _, ok := found[name]; !ok {
			drift = append(drift, fmt.Sprintf("\t%q: 0, // was %d: drop the pin", name, count))
		}
	}
	if len(drift) > 0 {
		sort.Strings(drift)
		t.Errorf("%s moved from their pins. %s:\n%s", kind, hint, strings.Join(drift, "\n"))
	}
}

func TestEveryWithdrawalsStatementDecidesItsKind(t *testing.T) {
	root := filepath.Dir(testutil.MigrationsDir(t))
	statements, outbox := map[string]int{}, map[string]int{}
	texts, tables := map[[2]string][]string{}, map[[2]string][]string{}
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") ||
				strings.HasSuffix(name, ".pb.go") {
				return nil
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			relative = filepath.ToSlash(relative)
			site := scanWithdrawalsSites(t, path)
			if site.statements > 0 {
				statements[relative] = site.statements
			}
			if site.outbox > 0 {
				outbox[relative] = site.outbox
			}
			for holder, found := range site.texts {
				texts[[2]string{relative, holder}] = found
			}
			for holder, found := range site.tables {
				tables[[2]string{relative, holder}] = found
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", top, err)
		}
	}
	// Anti-vacuity: a scan that lost its way would find nothing and pass.
	if len(statements) < 50 || len(outbox) < 5 {
		t.Fatalf("found withdrawals statements in %d files and outbox writers in %d: the scan lost its way",
			len(statements), len(outbox))
	}
	requireWithdrawalsPinned(t, "withdrawals statements in Go", withdrawalsStatements, statements,
		"Decide each new one's kind: a merchant's reader names kind = 'payout' and joins payoutReaders, a total "+
			"labels its kind and joins kindTotals, a lane's own row says why in its file's pin")
	requireWithdrawalsPinned(t, "Go outbox writers", outboxWriters, outbox,
		"A withdrawal's event is a payout's only: say in the pin what keeps an internal move's out")
	for _, reader := range payoutReaders {
		holder := [2]string{reader.file, reader.holder}
		if len(tables[holder]) == 0 {
			t.Errorf("%s %s reads no withdrawals: drop it from payoutReaders, or follow its rename", reader.file,
				reader.holder)
			continue
		}
		named := false
		for _, text := range texts[holder] {
			named = named || payoutOnly.MatchString(text)
		}
		if !named {
			t.Errorf("%s %s is a merchant's reader of withdrawals and never names kind = 'payout'", reader.file,
				reader.holder)
		}
	}
	for _, total := range kindTotals {
		found := tables[[2]string{total.file, total.holder}]
		if len(found) == 0 {
			t.Errorf("%s %s reads no withdrawals: drop it from kindTotals", total.file, total.holder)
		}
		for _, text := range found {
			if !namesKind.MatchString(text) {
				t.Errorf("%s %s counts withdrawals without their kind:\n%s", total.file, total.holder, text)
			}
		}
	}
}

// The schema's own outbox writers, each with what keeps an internal move's event out.
var schemaOutboxWriters = map[string]*regexp.Regexp{
	"append_withdrawal_lifecycle_event": regexp.MustCompile(`NEW\.kind\s*<>\s*'payout'`),
}

func TestEverySchemaOutboxWriterDecidesItsKind(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	var writers []struct {
		Name   string `gorm:"column:name"`
		Source string `gorm:"column:source"`
	}
	if err := db.Raw(`
		SELECT p.proname AS name, p.prosrc AS source
		  FROM pg_proc AS p JOIN pg_namespace AS n ON n.oid = p.pronamespace
		 WHERE n.nspname = 'public' AND p.prosrc ~* 'insert\s+into\s+(public\.)?outbox_events'`).
		Scan(&writers).Error; err != nil {
		t.Fatalf("read the functions: %v", err)
	}
	found := map[string]bool{}
	for _, writer := range writers {
		found[writer.Name] = true
		fence, pinned := schemaOutboxWriters[writer.Name]
		switch {
		case !pinned:
			t.Errorf("%s writes outbox rows: pin it in schemaOutboxWriters with what keeps an internal move's out",
				writer.Name)
		case !fence.MatchString(writer.Source):
			t.Errorf("%s writes outbox rows and no longer keeps an internal move's out (%s)", writer.Name, fence)
		}
	}
	for name := range schemaOutboxWriters {
		if !found[name] {
			t.Errorf("%s writes no outbox rows: drop its pin", name)
		}
	}
}

// The console's own statements and its resource over the table: a merchant's payout reads name kind = 'payout'.
func TestEveryConsoleWithdrawalsReadDecidesItsKind(t *testing.T) {
	found := map[string]int{}
	for _, statement := range consolePlanStatements(t) {
		if withdrawalsStatement.MatchString(statement.sql) {
			found[strings.SplitN(statement.where, ":", 2)[0]]++
		}
	}
	resources := regexp.MustCompile(`table:\s*["']withdrawals["']`)
	for _, dir := range []string{"", "api/", "resources/"} {
		names, err := filepath.Glob(consolePlanRoot + dir + "*.ts")
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if strings.HasSuffix(name, ".test.ts") || strings.HasSuffix(name, ".e2e.ts") {
				continue
			}
			source, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			if count := len(resources.FindAll(source, -1)); count > 0 {
				found[strings.TrimPrefix(name, consolePlanRoot)] += count
			}
		}
	}
	requireWithdrawalsPinned(t, "the console's withdrawals reads", consoleWithdrawalsStatements, found,
		"Decide each new one's kind: a payout read names kind = 'payout' and joins consolePayoutReaders")
	for _, reader := range consolePayoutReaders {
		source, err := os.ReadFile(consolePlanRoot + reader.file)
		if err != nil {
			t.Fatal(err)
		}
		held := regexp.MustCompile("(?s)const " + reader.constant + " = `(.*?)`;").FindSubmatch(source)
		switch {
		case held == nil:
			t.Errorf("%s holds no %s: drop it from consolePayoutReaders, or follow its rename", reader.file,
				reader.constant)
		case !payoutOnly.Match(held[1]):
			t.Errorf("%s %s reads payouts and never names kind = 'payout'", reader.file, reader.constant)
		}
	}
}
