package server

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatless/internal/buildinfo"
	"fiatless/internal/routes"
	"fiatless/internal/testutil"
)

// FiatlessScrapeFailing's runbook reads the cause from the log ("collect <metric>: ..."): the 503 body names nothing.
func TestAFailedScrapeLogsWhy(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	router := routes.NewRouter()
	registerMetricsRoute(router, newMetricsCollector(nil, nil, nil))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/metrics", nil))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(logs.String(), "the metrics scrape failed") ||
		!strings.Contains(logs.String(), "metrics collector has no database") {
		t.Fatalf("a failed scrape answered %d and logged %q, want 503 and its cause", response.Code, logs.String())
	}
}

// Every scrape names the build, so an alert or a report says which release raised it.
func TestTheScrapeNamesTheBuild(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()
	release, revision := buildinfo.Get()
	want := fmt.Sprintf("fiatless_build_info{commit=%q,version=%q} 1\n", revision, release)
	if rendered := renderAsRuntime(t, testutil.NewPostgresDB(t), nil); !strings.Contains(rendered, want) {
		t.Fatalf("the scrape does not hold %q:\n%s", want, rendered)
	}
}

func TestRenderPrometheusTextGroupsSeriesAndEscapesLabels(t *testing.T) {
	rendered := renderPrometheusText([]metricsSample{
		{name: "fiatless_up", kind: "gauge", value: 1, help: "Up."},
		{
			name: "fiatless_withdrawals", kind: "gauge", value: 3,
			help: "Withdrawals by status.", labels: map[string]string{"status": "queued"},
		},
		{
			name: "fiatless_withdrawals", kind: "gauge", value: 7,
			help: "Withdrawals by status.", labels: map[string]string{"status": "confirmed"},
		},
		{
			name: "fiatless_chain_ingest_conflicts", kind: "gauge", value: 1,
			help:   "Conflicts.",
			labels: map[string]string{"reason_code": `we"ird` + "\n", "network_id": "n1"},
		},
	})

	if strings.Count(rendered, "# TYPE fiatless_withdrawals gauge") != 1 ||
		strings.Count(rendered, "# HELP fiatless_withdrawals ") != 1 {
		t.Fatalf("metric header repeated:\n%s", rendered)
	}
	for _, want := range []string{
		"fiatless_up 1\n",
		`fiatless_withdrawals{status="queued"} 3` + "\n",
		`fiatless_withdrawals{status="confirmed"} 7` + "\n",
		`fiatless_chain_ingest_conflicts{network_id="n1",reason_code="we\"ird\n"} 1` + "\n",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered output missing %q:\n%s", want, rendered)
		}
	}
}

func TestEscapeMetricLabelValueTruncates(t *testing.T) {
	long := strings.Repeat("x", metricsLabelLimit+50)
	if got := escapeMetricLabelValue(long); len(got) != metricsLabelLimit {
		t.Fatalf("label length = %d, want %d", len(got), metricsLabelLimit)
	}
}

func TestMetricsCollectorRefusesWithoutDatabase(t *testing.T) {
	if _, err := newMetricsCollector(nil, nil, nil).render(context.Background()); err == nil {
		t.Fatal("render without a database returned no error")
	}
}

func TestMetricsRouteRequiresAnExplicitPolicy(t *testing.T) {
	scopes, protected := requiredScopes("GET", "/api/v1/metrics")
	if !protected {
		t.Fatal("metrics route has no authorization policy")
	}
	if len(scopes) != 1 || string(scopes[0]) != "admin:metrics" {
		t.Fatalf("metrics scopes = %v, want [admin:metrics]", scopes)
	}
}

func TestMetricsCollectorCachesRenderedScrapes(t *testing.T) {
	collector := newMetricsCollector(nil, nil, nil)
	current := time.Unix(1_700_000_000, 0)
	collector.now = func() time.Time { return current }
	collector.rendered = "# cached\n"
	collector.expires = current.Add(time.Second)

	// A nil database would fail collection, so a successful render proves the cache answered.
	got, err := collector.render(context.Background())
	if err != nil || got != "# cached\n" {
		t.Fatalf("cached render = %q, %v", got, err)
	}

	current = current.Add(2 * time.Second)
	if _, err := collector.render(context.Background()); err == nil {
		t.Fatal("expired cache did not re-collect")
	}
}
