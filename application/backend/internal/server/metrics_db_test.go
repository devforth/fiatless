package server

import (
	"context"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// TestMetricsCollectorRunsAgainstRealSchema is the check that matters: every
// query names real tables and columns the runtime role can read. A typo here
// would otherwise only surface as a permanently failing scrape in production.
func TestMetricsCollectorRunsAgainstRealSchema(t *testing.T) {
	// This package starts the container per database-backed test rather than in
	// a TestMain, because the shared handle is torn down by each cleanup.
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	collector := newMetricsCollector(testutil.NewPostgresDB(t))

	rendered, err := collector.render(context.Background())
	if err != nil {
		t.Fatalf("render metrics: %v", err)
	}
	if !strings.Contains(rendered, "fiatless_up 1\n") {
		t.Fatalf("missing liveness series:\n%s", rendered)
	}
	// Backlog gauges must be present on an idle system too — an absent series
	// and a zero series mean opposite things to an alert.
	for _, want := range []string{
		"# TYPE fiatless_outbox_events_unpublished gauge",
		"fiatless_outbox_events_unpublished 0",
		"# TYPE fiatless_outbox_oldest_unpublished_seconds gauge",
		"fiatless_outbox_oldest_unpublished_seconds 0",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered output missing %q:\n%s", want, rendered)
		}
	}

	// Every grouped query must execute; an empty table simply contributes no
	// series, but a broken query fails the render above.
	if err := collector.db.Exec(`
		INSERT INTO webhook_endpoints (id, project_id, url, created_by)
		VALUES (gen_random_uuid(), ?, 'https://merchant.example.com/hook', 'metrics-test')
	`, defaultMetricsProjectID).Error; err != nil {
		t.Fatalf("seed endpoint: %v", err)
	}
	if err := collector.db.Exec(`
		INSERT INTO outbox_events (
			id, project_id, deduplication_key, event_type, aggregate_type,
			aggregate_id, schema_version, payload, occurred_at, available_at
		) VALUES (
			gen_random_uuid(), ?, 'metrics-test', 'deposit.confirmed', 'wallet',
			'w1', 1, '{}'::jsonb, now(), now()
		)
	`, defaultMetricsProjectID).Error; err != nil {
		t.Fatalf("seed event: %v", err)
	}

	collector.expires = collector.now()
	rendered, err = collector.render(context.Background())
	if err != nil {
		t.Fatalf("re-render metrics: %v", err)
	}
	if !strings.Contains(rendered, "fiatless_outbox_events_unpublished 1") {
		t.Fatalf("backlog gauge did not move:\n%s", rendered)
	}
	if strings.Contains(rendered, "fiatless_outbox_oldest_unpublished_seconds 0\n") {
		t.Fatalf("oldest-unpublished age stayed at zero with a backlog:\n%s", rendered)
	}
}

const defaultMetricsProjectID = "00000000-0000-0000-0000-000000000001"
