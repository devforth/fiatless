package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const sharedReorgFreezeSlug = "_reorg_cases_share_a_freeze_and_a_sweep_case_has_a_door"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheSharedReorgFreezeRollbackRestoresEachPriorDefinition(t *testing.T) {
	up := migrationBySlug(t, sharedReorgFreezeSlug, "up")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	upText := migrationText(t, up)
	downText := migrationText(t, migrationBySlug(t, sharedReorgFreezeSlug, "down"))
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
		"validate_new_outbound_canonical_reorg_account_fence", "validate_new_evm_sweep_canonical_reorg_account_fence",
		"validate_outbound_canonical_reorg_case_fences", "validate_evm_sweep_canonical_reorg_case_fences",
		"validate_outbound_canonical_reorg_account_state", "protect_evm_sweep_canonical_reorg_case",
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
	const lifecycle = "ck_evm_sweep_canonical_reorg_case_lifecycle"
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
	if functionDefinition(t, upText, "reorg_case_fences_account") == "" ||
		!strings.Contains(downText, "DROP FUNCTION public.reorg_case_fences_account(uuid);") {
		t.Error("the rollback leaves the shared ownership helper behind")
	}
	if !strings.Contains(downText, "DROP COLUMN superseded_audit_event_id,\n    DROP COLUMN superseded_reason_code;") {
		t.Error("the rollback leaves the supersession columns behind")
	}
}
