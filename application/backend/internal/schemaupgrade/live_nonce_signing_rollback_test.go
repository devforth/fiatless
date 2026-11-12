package schemaupgrade

import (
	"strings"
	"testing"
)

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheLiveNonceRollbackRestoresTheLifecycleGuard(t *testing.T) {
	const slug = "_an_evm_payout_keeps_signing_while_its_nonce_is_live"
	requireTheRollbackRestores(t, slug, "protect_withdrawal_identity_and_lifecycle")
	if down := migrationText(t, migrationBySlug(t, slug, "down")); !strings.Contains(down,
		"DROP FUNCTION public.evm_payout_holds_a_live_nonce(uuid);") {
		t.Error("the rollback leaves public.evm_payout_holds_a_live_nonce behind")
	}
}
