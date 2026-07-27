package server

import (
	"context"
	"strings"
	"testing"
	"time"
)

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

	// Prometheus rejects a metric whose HELP/TYPE repeats or whose series are
	// interleaved, so both series of one metric must be contiguous under one
	// header pair.
	if strings.Count(rendered, "# TYPE fiatless_withdrawals gauge") != 1 ||
		strings.Count(rendered, "# HELP fiatless_withdrawals ") != 1 {
		t.Fatalf("metric header repeated:\n%s", rendered)
	}
	for _, want := range []string{
		"fiatless_up 1\n",
		`fiatless_withdrawals{status="queued"} 3` + "\n",
		`fiatless_withdrawals{status="confirmed"} 7` + "\n",
		// Labels are sorted so a scrape diff stays stable, and a quote or
		// newline out of the database cannot break the exposition format.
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

// TestMetricsCollectorRefusesWithoutDatabase proves a scrape fails loudly
// rather than reporting an all-zero system.
func TestMetricsCollectorRefusesWithoutDatabase(t *testing.T) {
	if _, err := newMetricsCollector(nil).render(context.Background()); err == nil {
		t.Fatal("render without a database returned no error")
	}
}

// TestMetricsRouteRequiresAnExplicitPolicy proves the scrape endpoint is
// authenticated like every other API route rather than exposing business
// volume to anyone who can reach the port.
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
	collector := newMetricsCollector(nil)
	current := time.Unix(1_700_000_000, 0)
	collector.now = func() time.Time { return current }
	collector.rendered = "# cached\n"
	collector.expires = current.Add(time.Second)

	// A nil database would fail collection, so a successful render proves the
	// cache answered without touching it.
	got, err := collector.render(context.Background())
	if err != nil || got != "# cached\n" {
		t.Fatalf("cached render = %q, %v", got, err)
	}

	current = current.Add(2 * time.Second)
	if _, err := collector.render(context.Background()); err == nil {
		t.Fatal("expired cache did not re-collect")
	}
}
