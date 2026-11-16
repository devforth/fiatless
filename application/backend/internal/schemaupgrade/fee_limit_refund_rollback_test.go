package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheFeeLimitRefundRollbackRestoresTheFenceItReplaced(t *testing.T) {
	requireTheRollbackRestores(t, "_a_tron_payout_over_its_fee_limit_spends_no_attempt",
		"protect_withdrawal_lease_fence")
}
