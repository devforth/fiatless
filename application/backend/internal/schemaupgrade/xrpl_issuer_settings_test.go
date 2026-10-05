package schemaupgrade

import "testing"

// prove-reversible cannot see this: its up-one re-applies the migration before the dump.
func TestTheIssuerSettingsRollbackRestoresTheTrustLineRefusal(t *testing.T) {
	requireTheRollbackRestores(t, "_an_xrpl_issuers_global_freeze_or_transfer_fee_pays_nothing",
		"xrpl_trust_line_refusal")
}
