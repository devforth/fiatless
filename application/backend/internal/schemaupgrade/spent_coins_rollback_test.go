package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheSpentCoinsRollbackRestoresTheSignedReservationGuard(t *testing.T) {
	requireTheRollbackRestores(t, "_a_bitcoin_coin_spent_elsewhere_is_waited_for_or_ends_its_payout",
		"reject_release_of_signed_bitcoin_reservation")
}
