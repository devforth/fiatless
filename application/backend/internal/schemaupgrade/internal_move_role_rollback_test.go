package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies the kind-aware guard before the dump.
func TestTheInternalMoveRoleRollbackRestoresTheConfirmationGuardVerbatim(t *testing.T) {
	const guard = "FUNCTION public.validate_withdrawal_confirmation_project_link()"
	want := migrationFunction(t, "176_the_legacy_shims_leave_and_one_function_refuses_every_immutable_write.up.sql",
		guard, "\n$function$;")
	if got := migrationFunction(t, "178_an_internal_move_is_seen_through_its_sweep_role.down.sql",
		guard, "\n$function$;"); got != want {
		t.Errorf("the rollback does not restore the confirmation guard verbatim.\ninstalled:\n%s\n\nrestored:\n%s",
			want, got)
	}
}
