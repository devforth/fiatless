package schemaupgrade

import (
	"strings"
	"testing"
)

// prove-reversible cannot see this: its up-one re-applies version 41 before the dump.
func TestVersionFortyOnesDownRestoresVersionFortysCountsVerbatim(t *testing.T) {
	const installed, rollback = "40_treasury_custody_and_the_count.up.sql", "41_staked_trx_and_a_count_of_zero.down.sql"
	for _, tc := range []struct{ signature, end string }{
		{"FUNCTION public.validate_treasury_count() RETURNS trigger", "\n$$;"},
		{"CONSTRAINT ck_treasury_counts_amounts CHECK (", "counted),"},
	} {
		was, restored := migrationFunction(t, installed, tc.signature, tc.end), migrationFunction(t, rollback, tc.signature, tc.end)
		if was != restored {
			t.Errorf("version 41's down does not restore %s verbatim.\nversion 40 installed:\n%s\n\nversion 41's down restores:\n%s",
				tc.signature, was, restored)
		}
	}
	body := migrationText(t, rollback)
	for _, column := range []string{"posting_id", "audit_event_id"} {
		if !strings.Contains(body, "ALTER COLUMN "+column+" SET NOT NULL") {
			t.Errorf("version 41's down leaves treasury_counts.%s nullable, as version 40 never had it", column)
		}
	}
}
