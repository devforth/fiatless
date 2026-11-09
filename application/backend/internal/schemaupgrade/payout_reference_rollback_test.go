package schemaupgrade

import (
	"strings"
	"testing"
)

const payoutReferenceSlug = "_a_payout_reference_outlives_its_idempotency_key"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestThePayoutReferenceRollbackRestoresTheEventPayload(t *testing.T) {
	requireTheRollbackRestores(t, payoutReferenceSlug, "withdrawal_event_payload")
	down := migrationText(t, migrationBySlug(t, payoutReferenceSlug, "down"))
	// The function first: it reads the column the rollback then drops.
	restored := strings.Index(down, "CREATE OR REPLACE FUNCTION public.withdrawal_event_payload(")
	dropped := strings.Index(down, "ALTER TABLE public.withdrawals DROP COLUMN external_id;")
	if restored < 0 || dropped < restored ||
		!strings.Contains(down, "DROP FUNCTION public.protect_withdrawal_external_id();") {
		t.Fatal("the rollback does not restore the payload before it drops the reference and its guard")
	}
}
