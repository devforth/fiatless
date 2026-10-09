package schemaupgrade

import (
	"strings"
	"testing"
)

// prove-reversible cannot see this: its up-one re-applies the rule before the dump.
func TestTheLagToleranceRollbackRestoresTheReservationGuardVerbatim(t *testing.T) {
	const (
		guard   = "FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation()"
		comment = "COMMENT ON " + guard + " IS"
		down    = "101_a_lag_inside_the_confirmation_depth_is_healthy.down.sql"
	)
	want := migrationFunction(t, "55_a_payout_outlives_a_token_admission.up.sql", guard, "\n$_$;")
	if got := migrationFunction(t, down, guard, "\n$_$;"); got != want {
		t.Errorf("the rollback does not restore the reservation guard verbatim.\ninstalled:\n%s\n\nrestored:\n%s", want, got)
	}
	wantComment := migrationFunction(t, "8_functions_triggers_views_constraints_grants.up.sql", comment, "';\n")
	if got := migrationFunction(t, down, comment, "';\n"); got != wantComment {
		t.Errorf("the rollback does not restore the guard's comment verbatim.\ninstalled:\n%s\n\nrestored:\n%s",
			wantComment, got)
	}
	if !strings.Contains(migrationText(t, down), "\nDROP FUNCTION public.scanner_lag_within_confirmations(uuid, bigint);\n") {
		t.Error("the rollback leaves the lag rule's function behind")
	}
}
