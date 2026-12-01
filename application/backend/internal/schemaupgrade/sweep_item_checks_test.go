package schemaupgrade

import (
	"strings"
	"testing"
)

const sweepItemChecksSlug = "_a_large_sweep_session_checks_one_item_and_a_cut_spends_no_attempt"

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheSweepItemChecksRollbackRestoresEachPriorDefinition(t *testing.T) {
	requireTheRollbackRestores(t, sweepItemChecksSlug, "check_evm_sweep_reservation_consistency",
		"check_evm_sweep_execution_parent_consistency", "protect_withdrawal_lease_fence")
	down := migrationText(t, migrationBySlug(t, sweepItemChecksSlug, "down"))
	for _, undo := range []string{
		"DROP FUNCTION public.assert_evm_sweep_item_reservation_consistency(checked_session_id uuid, checked_item_id uuid);",
		"DROP FUNCTION public.assert_evm_sweep_item_execution_parent_consistency(checked_session_id uuid, checked_item_id uuid);",
		"DROP INDEX public.idx_evm_sweep_items_queued;",
		"ALTER TABLE public.deposit_wallets ALTER COLUMN blockchain_id RESET (n_distinct);",
	} {
		if !strings.Contains(down, undo) {
			t.Errorf("the rollback does not undo with %q", undo)
		}
	}
}
