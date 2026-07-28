package server

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// The alert definitions and the runbook they point at. Repository-owned
// reference configuration: nothing here deploys a monitoring platform or
// claims one exists.
const (
	alertRulesPath = "../../../../docs/runbooks/lane-backlog-alerts.yml"
	runbookDir     = "../../../../docs/runbooks"
)

// requiredAlertDomains is the U9 list. Each entry names a metric that must
// appear in at least one rule, so "we ship alerts" cannot quietly mean "we ship
// alerts for four of the seven things that can stop money moving".
var requiredAlertDomains = map[string]string{
	"scanner":        "fiatless_chain_sync_checkpoint_age_seconds",
	"history":        "fiatless_wallet_history_sync",
	"outbound":       "fiatless_withdrawals",
	"consolidation":  "fiatless_evm_sweep_sessions",
	"reorg":          "fiatless_outbound_reorg_cases",
	"reconciliation": "fiatless_outbound_reconciliation_cases",
	"webhook":        "fiatless_outbox_oldest_unpublished_seconds",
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

// TestAlertRulesFireOnMetricsThisBuildActuallyExports.
//
// An alert on a metric that is never exported, or on a label value no row can
// ever hold, is silent forever — and a silent alert is worse than none,
// because it reports that someone is watching. This test refuses all three
// ways of getting there: an unexported metric, an impossible label value, and
// a runbook link that goes nowhere.
func TestAlertRulesFireOnMetricsThisBuildActuallyExports(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	rules := loadAlertRules(t)
	db := testutil.NewPostgresDB(t)
	exported := exportedMetricNames(t, db)

	metricReference := regexp.MustCompile(`fiatless_[a-z0-9_]+`)
	labelMatcher := regexp.MustCompile(`(\w+)\s*(?:=|!=|=~|!~)\s*"([^"]*)"`)

	seenAlerts := map[string]struct{}{}
	usedMetrics := map[string]struct{}{}
	rulesChecked := 0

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

			if severity := rule.Labels["severity"]; severity != "page" && severity != "ticket" {
				t.Errorf("%s: severity = %q, want page or ticket; an alert nobody routes is not an alert",
					rule.Alert, severity)
			}
			if strings.TrimSpace(rule.Annotations["summary"]) == "" {
				t.Errorf("%s: no summary; the person woken by it must be told what broke", rule.Alert)
			}
			assertRunbookResolves(t, rule.Alert, rule.Annotations["runbook"])

			metrics := metricReference.FindAllString(rule.Expr, -1)
			if len(metrics) == 0 {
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
	// The runbook's own queries — the dashboard panels and the diagnostics an
	// operator is told to run — are held to the same standard. A panel on a
	// metric that does not exist renders an empty graph, which reads as "no
	// problem".
	runbook, err := os.ReadFile(filepath.Join(runbookDir, "lane-backlog-alerts.md"))
	if err != nil {
		t.Fatalf("read runbook: %v", err)
	}
	for _, metric := range metricReference.FindAllString(string(runbook), -1) {
		if _, ok := exported[metric]; !ok {
			t.Errorf("the runbook names %s, which this build never exports", metric)
		}
	}
	for domain, metric := range requiredAlertDomains {
		if _, ok := usedMetrics[metric]; !ok {
			t.Errorf("no alert covers %s (expected a rule on %s)", domain, metric)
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

// assertRunbookResolves requires the link to name a file that exists and, when
// it carries a fragment, a heading in that file. A runbook link that 404s is
// found at 3am by the person who needed it.
func assertRunbookResolves(t *testing.T, alert, link string) {
	t.Helper()
	if link == "" {
		t.Errorf("%s: no runbook annotation", alert)
		return
	}
	path, fragment, _ := strings.Cut(link, "#")
	path = strings.TrimPrefix(path, "docs/runbooks/")
	body, err := os.ReadFile(filepath.Join(runbookDir, path))
	if err != nil {
		t.Errorf("%s: runbook %q does not resolve: %v", alert, link, err)
		return
	}
	if fragment == "" {
		return
	}
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(line, "#") {
			continue
		}
		if headingAnchor(line) == fragment {
			return
		}
	}
	t.Errorf("%s: runbook %s has no section anchored #%s", alert, path, fragment)
}

// headingAnchor renders a markdown heading the way a viewer links to it:
// lowercase, spaces to hyphens, punctuation dropped.
func headingAnchor(line string) string {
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

// assertLabelValuesArePossible checks a matcher's values against the database's
// own CHECK constraints. A rule on status="operator-attention" when the column
// admits only 'operator_attention' is silent forever, and looks exactly like a
// rule that is simply not firing.
func assertLabelValuesArePossible(t *testing.T, db *gorm.DB, alert, metric string, matchers [][]string) {
	t.Helper()
	table := stateQueryTable(metric)
	if table == "" {
		return // not a grouped state count; nothing to compare against.
	}
	definitions := checkConstraintText(t, db, table)
	for _, matcher := range matchers {
		label, value := matcher[1], matcher[2]
		if label != "status" || value == "" {
			continue
		}
		for _, alternative := range strings.Split(value, "|") {
			if !strings.Contains(definitions, "'"+alternative+"'") {
				t.Errorf("%s matches %s{%s=%q}, but no CHECK on %s admits that value, "+
					"so the rule can never fire.\nConstraints: %s",
					alert, metric, label, alternative, table, definitions)
			}
		}
	}
}

// stateQueryTable resolves a metric back to the table its grouped count reads,
// so the label values can be checked against that table's constraints.
func stateQueryTable(metric string) string {
	from := regexp.MustCompile(`(?i)FROM\s+([a-z_]+)`)
	for _, query := range metricsStateQueries {
		if query.metric != metric {
			continue
		}
		if match := from.FindStringSubmatch(query.sql); match != nil {
			return match[1]
		}
	}
	return ""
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

// exportedMetricNames is what this build can actually emit: the declared
// grouped state counts, plus every series a real scrape produces against a
// database seeded with a scanner checkpoint and a lane heartbeat.
func exportedMetricNames(t *testing.T, ownerDB *gorm.DB) map[string]struct{} {
	t.Helper()

	names := make(map[string]struct{}, len(metricsStateQueries)+16)
	for _, query := range metricsStateQueries {
		names[query.metric] = struct{}{}
	}

	seedHaltedCheckpoint(t, ownerDB)
	runtimeDB := openRuntimeDatabase(t, ownerDB)
	seedLaneHeartbeat(t, runtimeDB, "AlertFixtureLane")

	rendered, err := newMetricsCollector(runtimeDB).render(context.Background())
	if err != nil {
		t.Fatalf("render metrics: %v", err)
	}
	for _, line := range strings.Split(rendered, "\n") {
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

func sortedKeys(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
