package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheLiveSequenceRollbackRestoresTheSingleSendRule(t *testing.T) {
	requireTheRollbackRestores(t, "_a_payout_resigns_at_its_live_sequence_below_a_dead_one",
		"validate_new_xrpl_transaction_intent")
}
