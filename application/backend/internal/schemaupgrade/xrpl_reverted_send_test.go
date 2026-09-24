package schemaupgrade

import (
	"strings"
	"testing"
)

const (
	revertedSendVersion = "44_a_reverted_xrpl_send_is_not_a_landing"
	baselineFunctions   = "8_functions_triggers_views_constraints_grants.up.sql"
	xrplAbsenceProof    = "FUNCTION public.xrpl_signed_send_is_provably_absent(" +
		"checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean"
)

// prove-reversible cannot see this: its up-one re-applies version 44 before the dump.
func TestVersionFortyFoursDownRestoresVersionEightsProofVerbatim(t *testing.T) {
	installed := migrationFunction(t, baselineFunctions, xrplAbsenceProof, "\n$$;")
	restored := migrationFunction(t, revertedSendVersion+".down.sql", xrplAbsenceProof, "\n$$;")
	if installed != restored {
		t.Errorf("version 44's down does not restore the XRPL absence proof verbatim.\n"+
			"version 8 installed:\n%s\n\nversion 44's down restores:\n%s", installed, restored)
	}
}

// The proof is copied by hand: version 44 may stop counting a reversal as a landing and nothing else.
func TestVersionFortyFourOnlyStopsCountingAReversalAsALanding(t *testing.T) {
	const join = "                  AND landed.tx_hash = signed.tx_hash\n"
	const filter = "                  AND landed.state <> 'reverted'\n"
	eight := migrationFunction(t, baselineFunctions, xrplAbsenceProof, "\n$$;")
	fortyFour := migrationFunction(t, revertedSendVersion+".up.sql", xrplAbsenceProof, "\n$$;")
	if strings.Count(eight, join) != 1 || strings.Replace(eight, join, join+filter, 1) != fortyFour {
		t.Errorf("version 44's proof is not version 8's with only the reverted filter added:\n%s",
			fortyFour)
	}
}
