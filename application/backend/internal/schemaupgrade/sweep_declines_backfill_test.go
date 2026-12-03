package schemaupgrade

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

const stoppedSweepSlug = "_a_stopped_sweep_is_its_policy_row_switched_off."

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
// a removal still the asset's newest policy change, and only while the asset has no policy, is recorded. It ends as
// the asset's policy row, switched off, with the amounts the removal took away.
func TestAnUpgradeRecordsTheRemovalsMadeBeforeAutoSweep(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", liveTreasury)
	backfill := sweepDeclineBackfill(t)
	fold, version := migrationFileBySlug(t, stoppedSweepSlug, "up")
	err := f.db.Transaction(func(tx *gorm.DB) error {
		// The fold's own rollback and every later one: the declines table as version 160 left it.
		mustExec(t, tx, evidenceGuard.ReplaceAllString(testutil.ConcatenatedDownMigrationsFrom(t, uint64(version)), ""))
		event := func(action, actor, reason, age string) {
			mustExec(t, tx, `
				INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at,
				       before_state)
				VALUES (gen_random_uuid(), 'admin_user', ?, ?, 'chain_asset', ?, jsonb_build_object('reason', ?::text),
				        clock_timestamp() - ?::interval,
				        '{"sweep_enabled": true, "minimum_sweep_amount": "25", "retain_amount": "1.5"}')`,
				actor, action, f.assetID.String(), reason, age)
		}
		declined := func() (string, string) {
			t.Helper()
			mustExec(t, tx, `DELETE FROM chain_sweep_declines`)
			mustExec(t, tx, backfill)
			var rows []struct{ By, Reason string }
			if err := tx.Raw(`SELECT declined_by AS by, decline_reason AS reason FROM chain_sweep_declines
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

		mustExec(t, tx, migrationBody(t, fold))
		var row string
		if err := tx.Raw(`
			SELECT concat_ws('|', enabled, trim_scale(minimum_sweep_amount), trim_scale(retain_amount), created_by, change_reason)
			  FROM chain_sweep_policies WHERE chain_asset_id = ?`, f.assetID).Scan(&row).Error; err != nil ||
			row != "f|25|1.5|operator:third|removed before auto sweep" {
			t.Fatalf("the removal ends as the policy row %q (%v), want it off with its own amounts", row, err)
		}
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("the upgrade's transaction: %v", err)
	}
}

// A stop made since version 189 left its row and a decline beside it: the row takes the decline's author and reason,
// and the rollback gives the decline back from it.
func TestAStoppedSweepKeepsWhoStoppedItBothWays(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", liveTreasury)
	mustExec(t, f.db, `
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, created_by, change_reason,
		       enabled)
		VALUES (?, ?, 50, 'operator:stopped', 'fee spike', false)`, f.assetID, f.blockchainID)
	fold, version := migrationFileBySlug(t, stoppedSweepSlug, "up")
	err := f.db.Transaction(func(tx *gorm.DB) error {
		mustExec(t, tx, evidenceGuard.ReplaceAllString(testutil.ConcatenatedDownMigrationsFrom(t, uint64(version)), ""))
		var decline string
		if err := tx.Raw(`SELECT declined_by || '|' || decline_reason FROM chain_sweep_declines WHERE chain_asset_id = ?`,
			f.assetID).Scan(&decline).Error; err != nil || decline != "operator:stopped|fee spike" {
			t.Fatalf("the rollback gives back the decline %q (%v)", decline, err)
		}
		mustExec(t, tx, `UPDATE chain_sweep_policies SET created_by = 'system:auto-sweep', change_reason = 'auto sweep default'`)
		mustExec(t, tx, migrationBody(t, fold))
		var row string
		if err := tx.Raw(`SELECT concat_ws('|', enabled, created_by, change_reason) FROM chain_sweep_policies
			WHERE chain_asset_id = ?`, f.assetID).Scan(&row).Error; err != nil || row != "f|operator:stopped|fee spike" {
			t.Fatalf("after the fold the stopped row is %q (%v), want who stopped it and why", row, err)
		}
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("the round trip: %v", err)
	}
}
