package schemaupgrade

import (
	"strconv"
	"strings"
	"testing"
)

const keptAnswerRetirementSlug = "_a_kept_nonce_answer_stops_counting_once_retired"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheKeptAnswerRetirementRollbackRestoresEachPriorDefinition(t *testing.T) {
	up, down := migrationBySlug(t, keptAnswerRetirementSlug, "up"), migrationBySlug(t, keptAnswerRetirementSlug, "down")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	upText, downText := migrationText(t, up), migrationText(t, down)
	earlier := upMigrationsBefore(t, version)
	for _, name := range []string{"evm_nonce_consumed_elsewhere", "evm_payout_nonce_consumed_elsewhere"} {
		before, from := "", ""
		for index := len(earlier) - 1; index >= 0 && before == ""; index-- {
			before, from = functionDefinition(t, migrationText(t, earlier[index]), name), earlier[index]
		}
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
	for _, dropped := range []string{
		"DROP TRIGGER evm_nonce_proof_retirements_guard ON public.evm_nonce_proof_retirements;",
		"DROP FUNCTION public.guard_evm_nonce_proof_retirement();", "DROP TABLE public.evm_nonce_proof_retirements;",
	} {
		if !strings.Contains(downText, dropped) {
			t.Errorf("the rollback leaves behind what %q drops", dropped)
		}
	}
}
