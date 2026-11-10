package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestThePaidPayoutRollbackRestoresEachGuardItReplaced(t *testing.T) {
	requireTheRollbackRestores(t, "_a_bitcoin_payout_another_transaction_paid_ends_confirmed",
		"protect_withdrawal_identity_and_lifecycle", "reject_release_of_signed_bitcoin_reservation",
		"reject_unproven_coins_spent_elsewhere_release")
}
