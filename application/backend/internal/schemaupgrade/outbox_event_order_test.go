package schemaupgrade

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

const outboxEventOrderSlug = "_no_two_events_of_one_aggregate_share_a_time."

// Found by slug, so a renumbering at merge cannot orphan the test.
func outboxEventOrderMigration(t *testing.T, direction string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+outboxEventOrderSlug+direction+".sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the outbox event order %s migration: %v %v", direction, matches, err)
	}
	return migrationText(t, filepath.Base(matches[0]))
}

// The up replaces nothing, so the down restores nothing: it drops the one trigger and function the up created.
func TestTheOutboxEventOrderDownDropsWhatItsUpCreated(t *testing.T) {
	up, down := outboxEventOrderMigration(t, "up"), outboxEventOrderMigration(t, "down")
	if strings.Contains(strings.ToUpper(up), "OR REPLACE") || regexp.MustCompile(`(?i)\bDROP\b`).MatchString(up) {
		t.Fatal("the up changes an object that existed before it, so its down must restore that object")
	}
	for _, altered := range regexp.MustCompile(`(?i)\bALTER\s+\w+\s+([a-z_.]+)`).FindAllStringSubmatch(up, -1) {
		if altered[1] != "public.order_outbox_event_within_its_aggregate" {
			t.Fatalf("the up alters %s, which existed before it, so its down must restore it", altered[1])
		}
	}
	var created []string
	for _, match := range regexp.MustCompile(`CREATE (FUNCTION|TRIGGER) ([a-z_.]+)`).FindAllStringSubmatch(up, -1) {
		created = append(created, match[1]+" "+match[2])
	}
	if want := []string{"FUNCTION public.order_outbox_event_within_its_aggregate",
		"TRIGGER outbox_events_ordered_within_their_aggregate"}; !slices.Equal(created, want) {
		t.Fatalf("the up creates %v, want %v", created, want)
	}
	for _, drop := range []string{
		"DROP TRIGGER outbox_events_ordered_within_their_aggregate ON public.outbox_events;",
		"DROP FUNCTION public.order_outbox_event_within_its_aggregate();",
	} {
		if !strings.Contains(down, drop) {
			t.Errorf("the down does not run %s", drop)
		}
	}
	if regexp.MustCompile(`\bCREATE\b`).MatchString(down) {
		t.Error("the down creates something the up never replaced")
	}
}
