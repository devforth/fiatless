package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestThePayoutEventRollbackRestoresEachPriorDefinition(t *testing.T) {
	requireTheRollbackRestores(t, "_a_payout_event_says_what_get_payout_says",
		"withdrawal_event_payload", "append_withdrawal_lifecycle_event", "hold_new_work_during_recovery")
}
