package schemaupgrade

import "testing"

const landsNoMoreSlug = "_a_settled_tron_payout_that_can_land_no_more_ends_failed"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheLandsNoMoreRollbackRestoresBothGuards(t *testing.T) {
	requireTheRollbackRestores(t, landsNoMoreSlug,
		"protect_withdrawal_identity_and_lifecycle", "protect_outbound_canonical_reorg_case")
}
