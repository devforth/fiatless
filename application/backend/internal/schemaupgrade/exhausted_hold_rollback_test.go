package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheExhaustedHoldRollbackRestoresTheRecoveryFence(t *testing.T) {
	requireTheRollbackRestores(t, "_a_payout_keeps_its_last_attempt_while_a_recovery_is_open",
		"hold_new_work_during_recovery")
}
