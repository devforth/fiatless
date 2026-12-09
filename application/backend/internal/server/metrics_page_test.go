package server

import (
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

var updateMetricsPage = flag.Bool("update", false, "rewrite the docs site's metrics page from the code")

const metricsPagePath = docsSitePages + "/operate/reference/metrics.md"

type pageMetric struct {
	kind, help string
	labels     map[string]bool
}

var (
	metricHelp    = regexp.MustCompile(`^# HELP (\S+) (.*)$`)
	metricType    = regexp.MustCompile(`^# TYPE (\S+) (\S+)$`)
	metricSample  = regexp.MustCompile(`^([a-z_:][a-z0-9_:]*)(?:\{(.*)\})? \S+$`)
	metricLabel   = regexp.MustCompile(`([a-z_][a-z0-9_]*)="`)
	metricDefined = regexp.MustCompile(`(?:name|metric):\s*"(fiatless_[a-z0-9_]+)"`)
)

// The operator reference lists every metric the api exports, so a new one or a reworded help text moves the page.
func TestTheMetricsPageListsEveryMetric(t *testing.T) {
	metrics := scrapedMetrics(seededMetricsText(t, testutil.NewPostgresDB(t)))
	// Every name the collector's source defines must be on the page, so the seeding cannot leave one out.
	sources, err := filepath.Glob("metrics*.go")
	if err != nil {
		t.Fatal(err)
	}
	defined := map[string]bool{}
	for _, source := range sources {
		if strings.HasSuffix(source, "_test.go") {
			continue
		}
		text, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range metricDefined.FindAllStringSubmatch(string(text), -1) {
			defined[match[1]] = true
			if metrics[match[1]] == nil {
				t.Errorf("%s defines %s, which the seeded scrape never renders: seed it in seededMetricsText", source, match[1])
			}
		}
	}
	if len(defined) < 40 || len(metrics) < len(defined) {
		t.Fatalf("the collector's source defines %d metrics and the scrape names %d; the collector moved", len(defined),
			len(metrics))
	}
	page := metricsPage(metrics)
	if *updateMetricsPage {
		if err := os.WriteFile(metricsPagePath, []byte(page), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	committed, err := os.ReadFile(metricsPagePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(committed) != page {
		t.Fatalf("%s differs from the metrics the api exports: run go test ./internal/server -run "+
			"'^TestTheMetricsPageListsEveryMetric$' -update", metricsPagePath)
	}
}

// Each metric of a scrape with its type, labels and help, and each state count although it rendered no series.
func scrapedMetrics(scrape string) map[string]*pageMetric {
	metrics := map[string]*pageMetric{}
	entry := func(name string) *pageMetric {
		if metrics[name] == nil {
			metrics[name] = &pageMetric{labels: map[string]bool{}}
		}
		return metrics[name]
	}
	for _, query := range metricsStateQueries {
		state := entry(query.metric)
		state.kind, state.help, state.labels[query.label] = "gauge", query.help, true
		if query.byKind {
			state.labels["kind"] = true
		}
	}
	for _, line := range strings.Split(scrape, "\n") {
		if match := metricHelp.FindStringSubmatch(line); match != nil {
			entry(match[1]).help = strings.NewReplacer(`\n`, " ", `\\`, `\`).Replace(match[2])
		} else if match := metricType.FindStringSubmatch(line); match != nil {
			entry(match[1]).kind = match[2]
		} else if match := metricSample.FindStringSubmatch(line); match != nil {
			for _, label := range metricLabel.FindAllStringSubmatch(match[2], -1) {
				entry(match[1]).labels[label[1]] = true
			}
		}
	}
	return metrics
}

func metricsPage(metrics map[string]*pageMetric) string {
	cell := strings.NewReplacer("|", `\|`, "<", "&lt;")
	var page strings.Builder
	page.WriteString("---\ntitle: \"Metrics\"\n---\n\n# Metrics\n\n")
	page.WriteString("Every metric the api exports at `GET /api/v1/admin/metrics`, with its type, its labels and its help " +
		"text. [Monitoring](../connect/monitoring.md) says how Prometheus scrapes it, and [Alerts](alerts.md) lists the " +
		"rules that read these metrics. A test writes this page from the code.\n\n")
	page.WriteString("| Metric | Type | Labels | Help |\n|---|---|---|---|\n")
	for _, name := range slices.Sorted(maps.Keys(metrics)) {
		labels := slices.Sorted(maps.Keys(metrics[name].labels))
		for i, label := range labels {
			labels[i] = "`" + label + "`"
		}
		fmt.Fprintf(&page, "| `%s` | %s | %s | %s |\n", name, metrics[name].kind, strings.Join(labels, ", "),
			cell.Replace(metrics[name].help))
	}
	return page.String()
}

func TestTheMetricsPageNamesEachMetricOnceWithItsLabels(t *testing.T) {
	t.Parallel()
	page := metricsPage(scrapedMetrics(strings.Join([]string{
		`# HELP fiatless_up Always 1.`, `# TYPE fiatless_up gauge`, `fiatless_up 1`,
		`# HELP fiatless_lane_stalled_seconds A | pipe and a <tag>.`, `# TYPE fiatless_lane_stalled_seconds gauge`,
		`fiatless_lane_stalled_seconds{lane="a",network_id="n"} 3`, `fiatless_lane_stalled_seconds{lane="b"} 4`,
	}, "\n")))
	for _, row := range []string{
		"| `fiatless_up` | gauge |  | Always 1. |",
		"| `fiatless_lane_stalled_seconds` | gauge | `lane`, `network_id` | A \\| pipe and a &lt;tag>. |",
		// A state count is on the page although the scrape held none of its series.
		"| `fiatless_withdrawals` | gauge | `kind`, `status` | " + metricsStateQueries[0].help + " |",
	} {
		if strings.Count(page, "\n"+row+"\n") != 1 {
			t.Errorf("the page does not hold this row once: %s\n%s", row, page)
		}
	}
}
