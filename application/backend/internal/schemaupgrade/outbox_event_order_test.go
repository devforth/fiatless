package schemaupgrade

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

const (
	outboxEventOrderSlug   = "_no_two_events_of_one_aggregate_share_a_time."
	outboxEventSpacingSlug = "_events_of_one_aggregate_read_a_millisecond_apart"
	outboxEventOrderFunc   = "public.order_outbox_event_within_its_aggregate"
)

// Found by slug, so a renumbering at merge cannot orphan the test.
func outboxEventOrderMigration(t *testing.T, direction string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+outboxEventOrderSlug+direction+".sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("the outbox event order %s migration: %v %v", direction, matches, err)
	}
	return migrationText(t, filepath.Base(matches[0]))
}

// From the function's signature to the end of its body.
func outboxEventOrderBody(t *testing.T, text string) string {
	t.Helper()
	start := strings.Index(text, "FUNCTION "+outboxEventOrderFunc+"() RETURNS trigger")
	if start < 0 {
		t.Fatalf("no %s in:\n%s", outboxEventOrderFunc, text)
	}
	stop := strings.Index(text[start:], "\n$$;")
	if stop < 0 {
		t.Fatalf("%s never closes", outboxEventOrderFunc)
	}
	return text[start : start+stop+len("\n$$;")]
}

// The spacing replaces the tie-break's body and nothing else, so its down puts that body back byte for byte.
func TestTheMillisecondSpacingDownRestoresTheTieBreakVerbatim(t *testing.T) {
	up := migrationText(t, migrationBySlug(t, outboxEventSpacingSlug, "up"))
	down := migrationText(t, migrationBySlug(t, outboxEventSpacingSlug, "down"))
	if want, got := outboxEventOrderBody(t, outboxEventOrderMigration(t, "up")), outboxEventOrderBody(t, down); got != want {
		t.Errorf("the down does not restore the tie-break verbatim.\ninstalled:\n%s\n\nrestored:\n%s", want, got)
	}
	ddl := regexp.MustCompile(`(?i)\b(CREATE(?:\s+OR\s+REPLACE)?|ALTER|DROP|COMMENT\s+ON|GRANT|REVOKE)\s+(?:\w+\s+)?([a-z_.]+)`)
	for name, text := range map[string]string{"up": up, "down": down} {
		changed := ddl.FindAllStringSubmatch(text, -1)
		if len(changed) != 1 || collapseSpace(changed[0][1]) != "CREATE OR REPLACE" || changed[0][2] != outboxEventOrderFunc {
			t.Errorf("the %s changes %v; it may only replace %s", name, changed, outboxEventOrderFunc)
		}
	}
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
