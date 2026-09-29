package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const supersededReorgCaseSlug = "_a_superseded_payout_ends_its_reorg_case"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestReorgCaseSupersessionRollbackRestoresEachPriorDefinition(t *testing.T) {
	up := migrationBySlug(t, supersededReorgCaseSlug, "up")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	upText := migrationText(t, up)
	downText := migrationText(t, migrationBySlug(t, supersededReorgCaseSlug, "down"))
	earlier := upMigrationsBefore(t, version)
	prior := func(find func(string) string) (string, string) {
		for index := len(earlier) - 1; index >= 0; index-- {
			if found := find(migrationText(t, earlier[index])); found != "" {
				return found, earlier[index]
			}
		}
		return "", ""
	}
	for _, name := range []string{
		"protect_outbound_canonical_reorg_case", "validate_outbound_canonical_reorg_case_fences",
	} {
		before, from := prior(func(text string) string { return functionDefinition(t, text, name) })
		if before == "" {
			t.Fatalf("no migration before %s defines public.%s", up, name)
		}
		if functionDefinition(t, upText, name) == before {
			t.Errorf("%s restates public.%s without changing it", up, name)
		}
		if restored := functionDefinition(t, downText, name); restored != before {
			t.Errorf("the rollback does not restore public.%s as %s left it:\n%s", name, from, restored)
		}
	}
	const lifecycle = "ck_outbound_canonical_reorg_case_lifecycle"
	before, from := prior(func(text string) string { return checkDefinition(t, text, lifecycle) })
	if before == "" {
		t.Fatalf("no migration before %s declares %s", up, lifecycle)
	}
	if checkDefinition(t, upText, lifecycle) == before {
		t.Errorf("%s restates %s without changing it", up, lifecycle)
	}
	if restored := checkDefinition(t, downText, lifecycle); restored != before {
		t.Errorf("the rollback restores %s as\n%s\nwant %s's\n%s", lifecycle, restored, from, before)
	}
	if !strings.Contains(downText, "DROP COLUMN superseded_audit_event_id,\n    DROP COLUMN superseded_reason_code;") {
		t.Error("the rollback leaves the supersession columns behind")
	}
}
