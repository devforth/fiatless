package schemaupgrade

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// The statement version 160 runs once, as its up file spells it.
func sweepDeclineBackfill(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t),
		migrationBySlug(t, "_a_network_sweeps_by_itself_until_a_person_turns_it_off", "up")))
	if err != nil {
		t.Fatal(err)
	}
	_, statement, found := strings.Cut(string(raw), "\nINSERT INTO public.chain_sweep_declines")
	statement, _, closed := strings.Cut(statement, ";\n")
	if !found || !closed {
		t.Fatal("version 160 no longer records the removals made before it")
	}
	return "INSERT INTO public.chain_sweep_declines" + statement
}

// An upgrade keeps a person's earlier removal, or the network's default would undo it at the lane's first tick: only
// a removal still the asset's newest policy change, and only while the asset has no policy, is recorded.
func TestAnUpgradeRecordsTheRemovalsMadeBeforeAutoSweep(t *testing.T) {
	t.Cleanup(startPostgres(t))
	f := seedBalanceFixture(t, "tron", "2b6653dc", liveTreasury)
	backfill := sweepDeclineBackfill(t)
	event := func(action, actor, reason, age string) {
		mustExec(t, f.db, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
			VALUES (gen_random_uuid(), 'admin_user', ?, ?, 'chain_asset', ?, jsonb_build_object('reason', ?::text),
			        clock_timestamp() - ?::interval)`, actor, action, f.assetID.String(), reason, age)
	}
	declined := func() (string, string) {
		t.Helper()
		mustExec(t, f.db, `DELETE FROM chain_sweep_declines`)
		mustExec(t, f.db, backfill)
		var rows []struct{ By, Reason string }
		if err := f.db.Raw(`SELECT declined_by AS by, decline_reason AS reason FROM chain_sweep_declines
			WHERE chain_asset_id = ?`, f.assetID).Scan(&rows).Error; err != nil || len(rows) > 1 {
			t.Fatalf("the backfill recorded %v (%v)", rows, err)
		}
		if len(rows) == 0 {
			return "", ""
		}
		return rows[0].By, rows[0].Reason
	}

	event("chain_asset.sweep_policy_removed", "operator:first", "stop TRX", "3 hours")
	event("chain_asset.sweep_policy", "operator:second", "sweep TRX again", "2 hours")
	if by, _ := declined(); by != "" {
		t.Fatalf("a removal a person undid since was recorded as %q's decline", by)
	}
	event("chain_asset.sweep_policy_removed", "operator:third", " ", "1 hour")
	if by, reason := declined(); by != "operator:third" || reason != "removed before auto sweep" {
		t.Fatalf("the newest removal was recorded as %q: %q", by, reason)
	}
	mustExec(t, f.db, `UPDATE chain_asset_states SET sweep_enabled = TRUE WHERE chain_asset_id = ?`, f.assetID)
	mustExec(t, f.db, `
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
		                                  created_by, change_reason)
		VALUES (?, ?, 50, 0, 'operator:fourth', 'by hand')`, f.assetID, f.blockchainID)
	if by, _ := declined(); by != "" {
		t.Fatalf("an asset with a policy was recorded as %q's decline", by)
	}
}
