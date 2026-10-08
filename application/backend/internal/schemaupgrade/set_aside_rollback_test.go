package schemaupgrade

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

const setAsideSlug = "_an_item_that_keeps_failing_the_same_way_waits_for_an_operator"

// prove-reversible only compares the schema the up rebuilds; this pins what the rollback itself takes away.
func TestTheSetAsideRollbackDropsOnlyWhatItsUpCreated(t *testing.T) {
	up := migrationText(t, migrationBySlug(t, setAsideSlug, "up"))
	down := migrationText(t, migrationBySlug(t, setAsideSlug, "down"))
	statements := func(text, pattern string) []string {
		var found []string
		for _, match := range regexp.MustCompile(`(?m)^`+pattern).FindAllString(text, -1) {
			found = append(found, strings.Join(strings.Fields(match), " "))
		}
		return found
	}
	if created := statements(up, `(CREATE|ALTER|DROP|REVOKE) [A-Z ]+public\.\w+`); !slices.Equal(created, []string{
		"CREATE TABLE public.lane_item_quarantine",
		"ALTER TABLE public.lane_item_quarantine",
	}) {
		t.Fatalf("the up creates or changes %q, want the new table alone", created)
	}
	if dropped := statements(down, `(CREATE|ALTER|DROP|GRANT|REVOKE|UPDATE|DELETE|INSERT)\b[^;]*`); !slices.Equal(dropped,
		[]string{"DROP TABLE public.lane_item_quarantine"}) {
		t.Fatalf("the rollback runs %q, want the table dropped and nothing else", dropped)
	}
	// The head's down runs first in any rollback, so it carries the previous head's lock and evidence guard verbatim.
	guard := func(text string) string {
		start, end := strings.Index(text, "LOCK TABLE public.evm_sweep_sessions"), strings.Index(text, "$evidence$;")
		if start < 0 || end < start {
			t.Fatal("no lock and evidence guard")
		}
		return text[start:end]
	}
	if previous := migrationText(t, migrationBySlug(t, "_the_console_cannot_plant_a_role_placeholder", "down")); guard(down) !=
		guard(previous) {
		t.Fatal("the rollback's lock and evidence guard drifted from the previous head's")
	}
}
