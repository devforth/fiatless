package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies version 40 before the dump.
func TestVersionFortysDownRestoresVersionThirtySevensViewsVerbatim(t *testing.T) {
	for _, view := range []string{"VIEW public.treasury_funding_networks AS", "VIEW public.treasury_funding_status AS"} {
		installed := migrationFunction(t, "37_treasury_funding_says_why.up.sql", view, ";\n")
		restored := migrationFunction(t, "40_treasury_custody_and_the_count.down.sql", view, ";\n")
		if installed != restored {
			t.Errorf("version 40's down does not restore %s verbatim.\nversion 37 installed:\n%s\n\nversion 40's down restores:\n%s",
				view, installed, restored)
		}
	}
}
