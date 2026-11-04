package schemaupgrade

import (
	"strings"
	"testing"
)

const statementNamingSlug = "_effects_are_named_once_per_write_not_once_per_effect"

// prove-reversible cannot see this: its up-one re-applies the statement trigger before the dump.
func TestTheStatementNamingRollbackRestoresTheRowNaming(t *testing.T) {
	requireTheRollbackRestores(t, statementNamingSlug, "name_requested_effect_at_insert")
	trigger := func(name string) string {
		t.Helper()
		text := migrationText(t, name)
		start := strings.Index(text, "TRIGGER chain_effects_name_requested_wallet ")
		if start < 0 {
			t.Fatalf("%s creates no naming trigger", name)
		}
		return text[start : start+strings.Index(text[start:], ";")]
	}
	installed := trigger("105_a_payment_written_during_a_decision_names_its_wallet.up.sql")
	if restored := trigger(migrationBySlug(t, statementNamingSlug, "down")); restored != installed {
		t.Errorf("the rollback does not restore version 105's trigger:\n%s\nwant:\n%s", restored, installed)
	}
}
