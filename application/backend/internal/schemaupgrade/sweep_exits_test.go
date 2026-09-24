package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies version 43 before the dump.
func TestVersionFortyThreesDownRestoresWhatItReplacesVerbatim(t *testing.T) {
	const down = "43_sweeps_expire_on_chain_time_and_end_on_a_failed_top_up.down.sql"
	for _, tc := range []struct{ installed, signature, end string }{
		{"30_every_family_proves_its_sweep_expiration.up.sql",
			"FUNCTION public.protect_evm_sweep_leg_execution()", "\n$function$;"},
		{"28_a_leg_rejected_before_send_releases_its_hold.up.sql",
			"FUNCTION public.protect_evm_sweep_fee_reservation()", "\n$function$;"},
		{"8_functions_triggers_views_constraints_grants.up.sql",
			"FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle()", "\n$$;"},
		{"28_a_leg_rejected_before_send_releases_its_hold.up.sql",
			"FUNCTION public.assert_evm_sweep_execution_parent_consistency(checked_session_id uuid)", "\n$function$;"},
		{"28_a_leg_rejected_before_send_releases_its_hold.up.sql",
			"ADD CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle", ";\n"},
	} {
		installed := migrationFunction(t, tc.installed, tc.signature, tc.end)
		restored := migrationFunction(t, down, tc.signature, tc.end)
		if installed != restored {
			t.Errorf("version 43's down does not restore %s verbatim.\n%s installed:\n%s\n\nversion 43's down restores:\n%s",
				tc.signature, tc.installed, installed, restored)
		}
	}
}
