package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies the exit before the dump.
func TestTheReorgedTopUpExitsDownRestoresWhatItReplacesVerbatim(t *testing.T) {
	const (
		installed = "53_a_fee_spike_spends_nothing_and_a_consumed_nonce_releases.up.sql"
		down      = "93_a_reorged_top_up_whose_nonce_was_taken_ends_its_plan.down.sql"
	)
	for _, signature := range []string{
		"FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle()",
		"FUNCTION public.assert_evm_sweep_execution_parent_consistency(checked_session_id uuid)",
	} {
		want := migrationFunction(t, installed, signature, "\n$function$;")
		if got := migrationFunction(t, down, signature, "\n$function$;"); got != want {
			t.Errorf("the reorged top-up exit's down does not restore %s verbatim.\ninstalled:\n%s\n\nrestored:\n%s",
				signature, want, got)
		}
	}
}

func TestTheParkedTopUpsTreasuryLaneDownRestoresWhatItReplacesVerbatim(t *testing.T) {
	const (
		installed = "56_an_outage_spends_no_attempt_and_a_settled_top_up_frees_the_treasury.up.sql"
		down      = "94_a_parked_top_up_whose_nonce_was_taken_frees_the_treasury.down.sql"
		view      = "VIEW public.active_evm_address_lanes AS"
	)
	want := migrationFunction(t, installed, view, ") lane;")
	if got := migrationFunction(t, down, view, ") lane;"); got != want {
		t.Errorf("the parked top-up's down does not restore the lane view verbatim.\ninstalled:\n%s\n\nrestored:\n%s",
			want, got)
	}
}
