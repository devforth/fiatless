package server

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const (
	alertRulesPath = "../../../deploy/alert-rules.yml"
	// The docs site, as an annotation or a runtime text cites it, and its pages in this repository.
	docsSiteURL   = "https://fiatless.devforth.io/"
	docsSitePages = "../../../frontend/docs-site"
)

// Each metric must appear in at least one alert rule.
var requiredAlertDomains = map[string]string{
	"scanner":          "fiatless_chain_sync_checkpoint_age_seconds",
	"scanner lag":      "fiatless_chain_sync_lag_seconds",
	"frozen head":      "fiatless_chain_sync_block_age_seconds",
	"lane failures":    "fiatless_task_consecutive_failures",
	"history":          "fiatless_wallet_history_sync",
	"outbound":         "fiatless_withdrawals",
	"payout fee limit": "fiatless_withdrawals_over_the_fee_limit",
	"unlanded payouts": "fiatless_withdrawal_unlanded_seconds",
	"consolidation":    "fiatless_bitcoin_sweep_runs",
	"unswept deposits": "fiatless_deposit_unswept_seconds",
	"lane progress":    "fiatless_lane_stalled_seconds",
	"readiness":        "fiatless_ready",
	"reorg":            "fiatless_outbound_reorg_cases",
	"reconciliation":   "fiatless_outbound_reconciliation_cases",
	"webhook":          "fiatless_outbox_oldest_unpublished_seconds",
	"webhook delivery": "fiatless_webhook_oldest_due_delivery_seconds",
	"deposit gaps":     "fiatless_deposit_gap_incidents_open",
	"balance checks":   "fiatless_deposit_balance_check_oldest_due_seconds",
	"set-aside":        "fiatless_lane_items_quarantined",
	"nonce drift":      "fiatless_evm_treasury_nonce_drift",
	"failed landings":  "fiatless_treasury_incidents_unacknowledged",
	"unrequested":      "fiatless_unrequested_arrivals_open",
	"sweep fee funds":  "fiatless_sweeps_waiting_for_native_funds",
	"recovery hold":    "fiatless_recovery_hold_open",
	"kept totals":      "fiatless_kept_totals_drifted",
	"kept totals age":  "fiatless_kept_totals_checked_seconds",
	"treasury binding": "fiatless_treasury_binding_halted",
	"deposit keys":     "fiatless_deposit_keys_set_aside",
	"payout approval":  "fiatless_payouts_without_approval_usd_24h",
	"approvals":        "fiatless_payout_approvals_by_one_person_10m",
	"approval wait":    "fiatless_payout_approval_oldest_wait_seconds",
	"security changes": "fiatless_security_changes_last_hour",
	"block retention":  "fiatless_chain_blocks",
}

type alertRuleFile struct {
	Groups []struct {
		Name  string `yaml:"name"`
		Rules []struct {
			Alert       string            `yaml:"alert"`
			Expr        string            `yaml:"expr"`
			For         string            `yaml:"for"`
			Labels      map[string]string `yaml:"labels"`
			Annotations map[string]string `yaml:"annotations"`
		} `yaml:"rules"`
	} `yaml:"groups"`
}

func TestAlertRulesFireOnMetricsThisBuildActuallyExports(t *testing.T) {
	rules := loadAlertRules(t)
	db := testutil.NewPostgresDB(t)
	exported := exportedMetricNames(t, db)

	metricReference := regexp.MustCompile(`fiatless_[a-z0-9_]+`)
	labelMatcher := regexp.MustCompile(`(\w+)\s*(?:=|!=|=~|!~)\s*"([^"]*)"`)

	seenAlerts := map[string]struct{}{}
	usedMetrics := map[string]struct{}{}
	rulesChecked := 0
	watchdog, replicaDown := false, false

	for _, group := range rules.Groups {
		for _, rule := range group.Rules {
			rulesChecked++
			if rule.Alert == "" || rule.Expr == "" {
				t.Fatalf("group %q has a rule with no alert name or no expression", group.Name)
			}
			if _, duplicate := seenAlerts[rule.Alert]; duplicate {
				t.Errorf("%s is defined twice", rule.Alert)
			}
			seenAlerts[rule.Alert] = struct{}{}

			// The alerting path's own heartbeat names no metric, and only a dead man's switch receives it.
			severity, heartbeat := rule.Labels["severity"], rule.Alert == "Watchdog"
			if heartbeat {
				watchdog = rule.Expr == "vector(1)" && severity == "watchdog"
			} else if severity != "page" && severity != "ticket" {
				t.Errorf("%s: severity = %q, want page or ticket; an alert nobody routes is not an alert",
					rule.Alert, severity)
			}
			replicaDown = replicaDown || (strings.HasPrefix(rule.Expr, "up == 0") && severity == "page")
			if strings.TrimSpace(rule.Annotations["summary"]) == "" {
				t.Errorf("%s: no summary; the person woken by it must be told what broke", rule.Alert)
			}
			if strings.Contains(rule.Annotations["summary"], "$labels.network_id") {
				t.Errorf("%s: the summary prints a network's id, which must be looked up; print $labels.network, its code",
					rule.Alert)
			}
			// Each rule's own section, which the generated alerts reference links too.
			if runbook := rule.Annotations["runbook"]; !strings.HasPrefix(runbook, docsSiteURL+"operate/alerts/") ||
				!strings.HasSuffix(runbook, "#"+strings.ToLower(rule.Alert)) {
				t.Errorf("%s: runbook %q, want its own section on an alert page, %soperate/alerts/<page>#%s",
					rule.Alert, runbook, docsSiteURL, strings.ToLower(rule.Alert))
			}
			assertRunbookResolves(t, rule.Alert, rule.Annotations["runbook"])

			metrics := metricReference.FindAllString(rule.Expr, -1)
			if len(metrics) == 0 && !heartbeat {
				t.Errorf("%s: expression names no fiatless metric: %q", rule.Alert, rule.Expr)
			}
			for _, metric := range metrics {
				usedMetrics[metric] = struct{}{}
				if _, ok := exported[metric]; !ok {
					t.Errorf("%s alerts on %s, which this build never exports; "+
						"the rule can never fire.\nExported: %s",
						rule.Alert, metric, strings.Join(sortedKeys(exported), ", "))
					continue
				}
				assertLabelValuesArePossible(t, db, rule.Alert, metric,
					labelMatcher.FindAllStringSubmatch(rule.Expr, -1))
			}
		}
	}

	if rulesChecked == 0 {
		t.Fatal("no alert rules were checked; this test would pass vacuously")
	}
	if !watchdog {
		t.Error("no Watchdog firing vector(1) as severity watchdog: nothing shows the alerting path itself stopped")
	}
	if !replicaDown {
		t.Error("no page on up == 0: a replica Prometheus cannot scrape goes unseen while another one answers")
	}
	assertEveryTreasuryIncidentKindIsAlerted(t, db, rules)
	pages, err := filepath.Glob(filepath.Join(docsSitePages, "operate", "alerts", "*.md"))
	// One page per rule group and the index.
	if err != nil || len(pages) < 10 {
		t.Fatalf("read %d alert pages (%v); the docs site moved", len(pages), err)
	}
	for _, page := range pages {
		body, err := os.ReadFile(page)
		if err != nil {
			t.Fatalf("read alert page: %v", err)
		}
		for _, metric := range metricReference.FindAllString(string(body), -1) {
			if _, ok := exported[metric]; !ok {
				t.Errorf("%s names %s, which this build never exports", filepath.Base(page), metric)
			}
		}
	}
	for domain, metric := range requiredAlertDomains {
		if _, ok := usedMetrics[metric]; !ok {
			t.Errorf("no alert covers %s (expected a rule on %s)", domain, metric)
		}
	}
}

// A kind no rule matches pages nobody: on Tron an outside outflow has no other signal.
func assertEveryTreasuryIncidentKindIsAlerted(t *testing.T, db *gorm.DB, rules alertRuleFile) {
	t.Helper()
	var definition string
	if err := db.Raw(`SELECT pg_get_constraintdef(oid) FROM pg_catalog.pg_constraint
		WHERE conrelid = 'public.treasury_incidents'::regclass AND conname = 'ck_treasury_incidents_kind'`).
		Scan(&definition).Error; err != nil {
		t.Fatalf("read the treasury incident kinds: %v", err)
	}
	kinds := regexp.MustCompile(`'([a-z_]+)'::text`).FindAllStringSubmatch(definition, -1)
	if len(kinds) < 5 {
		t.Fatalf("read %d kinds from %q; the check would be vacuous", len(kinds), definition)
	}
	selector := regexp.MustCompile(
		`fiatless_treasury_incidents_unacknowledged\{\s*kind\s*(=|!=|=~|!~)\s*"([^"]*)"\s*\}`)
	for _, kind := range kinds {
		alerted := false
		for _, group := range rules.Groups {
			for _, rule := range group.Rules {
				for _, match := range selector.FindAllStringSubmatch(rule.Expr, -1) {
					// PromQL anchors a label regex at both ends.
					matched := regexp.MustCompile(`^(?:` + match[2] + `)$`).MatchString(kind[1])
					switch match[1] {
					case "=":
						matched = kind[1] == match[2]
					case "!=":
						matched = kind[1] != match[2]
					case "!~":
						matched = !matched
					}
					alerted = alerted || matched
				}
			}
		}
		if !alerted {
			t.Errorf("no alert rule fires on a treasury incident of kind %s", kind[1])
		}
	}
}

func loadAlertRules(t *testing.T) alertRuleFile {
	t.Helper()
	body, err := os.ReadFile(alertRulesPath)
	if err != nil {
		t.Fatalf("read alert rules: %v", err)
	}
	var rules alertRuleFile
	if err := yaml.Unmarshal(body, &rules); err != nil {
		t.Fatalf("parse alert rules: %v", err)
	}
	return rules
}

func assertRunbookResolves(t *testing.T, alert, link string) {
	t.Helper()
	if link == "" {
		t.Errorf("%s: no runbook annotation", alert)
		return
	}
	path, fragment, _ := strings.Cut(link, "#")
	page, onSite := strings.CutPrefix(path, docsSiteURL)
	if !onSite {
		t.Errorf("%s: runbook %q is no page of %s", alert, link, docsSiteURL)
		return
	}
	if page == "" || strings.HasSuffix(page, "/") {
		page += "index"
	}
	file := filepath.Join(docsSitePages, page+".md")
	body, err := os.ReadFile(file)
	if err != nil {
		t.Errorf("%s: runbook %q does not resolve: %v", alert, link, err)
		return
	}
	if fragment == "" {
		return
	}
	for line := range strings.SplitSeq(string(body), "\n") {
		if !strings.HasPrefix(line, "#") {
			continue
		}
		if headingAnchor(line) == fragment {
			return
		}
	}
	t.Errorf("%s: runbook %s has no section anchored #%s", alert, path, fragment)
}

// The {#id} a docs site heading names, or its text slugged as GitHub and the site do.
func headingAnchor(line string) string {
	if _, id, explicit := strings.Cut(strings.TrimSpace(line), " {#"); explicit {
		return strings.TrimSuffix(id, "}")
	}
	text := strings.ToLower(strings.TrimSpace(strings.TrimLeft(line, "#")))
	var anchor strings.Builder
	for _, character := range text {
		switch {
		case character >= 'a' && character <= 'z', character >= '0' && character <= '9':
			anchor.WriteRune(character)
		case character == ' ' || character == '-':
			anchor.WriteByte('-')
		}
	}
	return anchor.String()
}

func assertLabelValuesArePossible(t *testing.T, db *gorm.DB, alert, metric string, matchers [][]string) {
	t.Helper()
	table, grouped := stateQueryTable(metric)
	matchers = slices.DeleteFunc(slices.Clone(matchers), func(matcher []string) bool {
		return matcher[1] != grouped || matcher[2] == ""
	})
	if table == "" || len(matchers) == 0 {
		return // not a grouped state count, or no value of its label; nothing to compare against.
	}
	definitions := checkConstraintText(t, db, table)
	// A value the metric's own query writes, such as a status it derives, is as possible as one a CHECK admits.
	for _, query := range metricsStateQueries {
		if query.metric == metric {
			definitions += " " + query.sql
		}
	}
	for _, matcher := range matchers {
		label, value := matcher[1], matcher[2]
		for alternative := range strings.SplitSeq(value, "|") {
			if !strings.Contains(definitions, "'"+alternative+"'") {
				t.Errorf("%s matches %s{%s=%q}, but no CHECK on %s admits that value, "+
					"so the rule can never fire.\nConstraints: %s",
					alert, metric, label, alternative, table, definitions)
			}
		}
	}
}

// The table a grouped state count reads and the label it groups by.
func stateQueryTable(metric string) (string, string) {
	from := regexp.MustCompile(`(?i)FROM\s+([a-z_]+)`)
	for _, query := range metricsStateQueries {
		if query.metric != metric {
			continue
		}
		if match := from.FindStringSubmatch(query.sql); match != nil {
			return match[1], query.label
		}
	}
	return "", ""
}

func checkConstraintText(t *testing.T, db *gorm.DB, table string) string {
	t.Helper()
	var definitions []string
	if err := db.Raw(`
		SELECT pg_get_constraintdef(oid)
		  FROM pg_catalog.pg_constraint
		 WHERE conrelid = ?::regclass AND contype = 'c'
	`, "public."+table).Scan(&definitions).Error; err != nil {
		t.Fatalf("read CHECK constraints on %s: %v", table, err)
	}
	if len(definitions) == 0 {
		t.Fatalf("%s has no CHECK constraints; the label-value comparison would be vacuous", table)
	}
	return strings.Join(definitions, " ")
}

func exportedMetricNames(t *testing.T, ownerDB *gorm.DB) map[string]struct{} {
	t.Helper()

	names := make(map[string]struct{}, len(metricsStateQueries)+16)
	for _, query := range metricsStateQueries {
		names[query.metric] = struct{}{}
	}
	for line := range strings.SplitSeq(seededMetricsText(t, ownerDB), "\n") {
		if !strings.HasPrefix(line, "# TYPE ") {
			continue
		}
		if fields := strings.Fields(line); len(fields) >= 3 {
			names[fields[2]] = struct{}{}
		}
	}
	if len(names) < len(metricsStateQueries) {
		t.Fatal("no metric names collected")
	}
	return names
}

// The scrape of a database seeded so that every series appears.
func seededMetricsText(t *testing.T, ownerDB *gorm.DB) string {
	t.Helper()
	seedHaltedCheckpoint(t, ownerDB)
	// Series that exist only while money is not moving.
	n := seedMoneyNetwork(t, ownerDB, "11155111")
	n.sweepPolicy(t)
	n.deposit(t, n.depositWallet(t), time.Hour)
	n.payout(t, "broadcast", 2*time.Hour, time.Hour, n.hash())
	retained := n.checkpoint(t, 5, 20*time.Minute, false)
	n.sweep(t, n.depositWallet(t), "queued", time.Hour, 0, "", "")
	// The balance checks' series exists once an address's history is walked.
	mustSeed(t, ownerDB, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()
		WHERE id = ?`, n.depositWallet(t).depositID)
	testutil.MustExec(t, ownerDB, `INSERT INTO evm_treasury_nonce_drifts (blockchain_id, address, pending_nonce, next_nonce)
		VALUES (?, ?, 5, 4)`, n.blockchainID, moneyTreasury)
	runtimeDB := openRuntimeDatabase(t, ownerDB)
	// The block series exist once a prune has run.
	if _, err := scan.NewRetention(runtimeDB, n.blockchainID, retained.stream, 1).Prune(context.Background()); err != nil {
		t.Fatalf("prune the network's blocks: %v", err)
	}
	scheduler := seedLaneHeartbeat(t, runtimeDB, "AlertFixtureLane")
	ready := func(context.Context) readinessReport { return readinessReport{Status: readinessReady} }

	collector := newMetricsCollector(runtimeDB, scheduler, ready)
	// A halted treasury's series exists only while one is halted.
	collector.halts = func() []provisioning.TreasuryHalt {
		return []provisioning.TreasuryHalt{{BlockchainID: n.blockchainID}}
	}
	// The drift series exist once a pass has read them.
	collector.checkKeptTotals(context.Background())
	rendered, err := collector.render(context.Background())
	if err != nil {
		t.Fatalf("render metrics: %v", err)
	}
	return rendered
}

func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
