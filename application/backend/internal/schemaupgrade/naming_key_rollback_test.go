package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies the asset key and the indexed naming before the dump.
func TestTheNamingKeyRollbackRestoresTheAddressKeyAndTheJoinedNaming(t *testing.T) {
	requireTheRollbackRestores(t, "_a_write_to_many_addresses_holds_one_naming_lock_per_asset",
		"unrequested_arrival_naming_key", "name_requested_effect_at_insert")
}
