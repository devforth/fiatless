package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies the confirming-to-broadcast arm before the dump.
func TestTheIncludedPayoutRollbackRestoresTheLifecycleGuardVerbatim(t *testing.T) {
	const guard = "FUNCTION public.protect_withdrawal_identity_and_lifecycle()"
	want := migrationFunction(t, "184_the_old_sweep_engine_leaves_the_schema.up.sql", guard, "\n$function$;")
	if got := migrationFunction(t, "186_a_payout_a_reorg_unlinks_waits_as_broadcast_again.down.sql",
		guard, "\n$function$;"); got != want {
		t.Errorf("the rollback does not restore the lifecycle guard verbatim.\ninstalled:\n%s\n\nrestored:\n%s",
			want, got)
	}
}
