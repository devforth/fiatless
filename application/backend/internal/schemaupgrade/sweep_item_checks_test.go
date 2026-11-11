package schemaupgrade

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

const sweepItemChecksSlug = "_a_large_sweep_session_checks_one_item_and_a_cut_spends_no_attempt"

// An item's checks are its session's checks narrowed to that item: a change to one copy alone fails here, so neither
// can drift from the other.
func TestTheItemChecksAreTheSessionChecksForOneItem(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)
	body := func(name string) string {
		t.Helper()
		var source string
		if err := db.Raw(`SELECT prosrc FROM pg_proc WHERE proname = ? AND pronamespace = 'public'::regnamespace`,
			name).Row().Scan(&source); err != nil {
			t.Fatalf("read public.%s: %v", name, err)
		}
		return source
	}
	for _, pair := range []struct {
		session, item string
		narrowed      []string
	}{
		{"assert_evm_sweep_reservation_consistency", "assert_evm_sweep_item_reservation_consistency",
			[]string{"WHERE item.session_id = checked_session_id", "WHERE item.id = checked_item_id"}},
		{"assert_evm_sweep_execution_parent_consistency", "assert_evm_sweep_item_execution_parent_consistency",
			[]string{"WHERE execution.session_id = checked_session_id", "WHERE execution.evm_sweep_item_id = checked_item_id",
				"WHERE item.session_id = checked_session_id", "WHERE item.id = checked_item_id"}},
	} {
		session := body(pair.session)
		if !strings.Contains(session, pair.narrowed[0]) {
			t.Fatalf("public.%s no longer reads its session as %q", pair.session, pair.narrowed[0])
		}
		if narrowed := strings.NewReplacer(pair.narrowed...).Replace(session); narrowed != body(pair.item) {
			t.Errorf("public.%s is not public.%s narrowed to one item; change both together", pair.item, pair.session)
		}
	}
}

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
