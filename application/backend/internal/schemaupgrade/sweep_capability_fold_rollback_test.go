package schemaupgrade

import (
	"strings"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

const sweepCapabilityFoldSlug = "_an_asset_sweeps_while_its_policy_row_is_enabled."

// prove-reversible cannot see this: its up-one re-applies the version before the dump.
func TestTheSweepCapabilityFoldRollbackRestoresEachPriorDefinition(t *testing.T) {
	up, version := migrationFileBySlug(t, sweepCapabilityFoldSlug, "up")
	down, _ := migrationFileBySlug(t, sweepCapabilityFoldSlug, "down")
	upText, downText := migrationText(t, up), migrationText(t, down)
	function := func(name string) func(string) string {
		return func(text string) string { return functionDefinition(t, text, name) }
	}
	for name, find := range map[string]func(string) string{
		"validate_withdrawal_asset_and_amount": function("validate_withdrawal_asset_and_amount"),
		"refresh_unswept_deposit_credits":      function("refresh_unswept_deposit_credits"),
		"chain_asset_deployments":              func(text string) string { return viewDefinition(text, "chain_asset_deployments") },
		// Not changed by the up: the down's rebuild of the table drops them by cascade and makes them again.
		"customer_payments": func(text string) string { return viewDefinition(text, "customer_payments") },
		"deposit_wallet_accepted_assets": func(text string) string {
			return viewDefinition(text, "deposit_wallet_accepted_assets")
		},
	} {
		before := priorDefinition(t, version, find)
		if before == "" || find(upText) == before || find(downText) != before {
			t.Errorf("the rollback does not restore public.%s as it was before version %d", name, version)
		}
	}
	// Dropped by the up, so made again as their last up wrote them.
	for _, name := range []string{"validate_chain_sweep_policy", "protect_sweep_capability_with_policy"} {
		before := priorDefinition(t, version, function(name))
		if before == "" || functionDefinition(t, upText, name) != "" || functionDefinition(t, downText, name) != before {
			t.Errorf("the rollback does not make public.%s again as it was before version %d", name, version)
		}
	}
}

// An upgrade and its rollback keep every row: an active asset's capability is its enabled row, and a row the old
// rules had no place for (an off, an inactive asset's) leaves with the fold undone.
func TestTheSweepCapabilityFoldKeepsEveryAssetBothWays(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", liveTreasury)
	token := f.tokenCoin(t, "USDC")
	mustExec(t, f.db, `
		INSERT INTO chain_asset_states (chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled,
		       verified_position, verification)
		SELECT ?, blockchain_id, 'active', true, true, 0, '{"source":"test"}'::jsonb
		  FROM chain_asset_states WHERE chain_asset_id = ?`, token, f.assetID)
	for _, asset := range []any{f.assetID, token} {
		mustExec(t, f.db, `
			INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, created_by,
			       change_reason)
			VALUES (?, ?, 1, 'ops@example.com', 'sweep it')`, asset, f.blockchainID)
	}
	mustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = false WHERE chain_asset_id = ?`, token)
	down, version := migrationFileBySlug(t, sweepCapabilityFoldSlug, "down")
	up, _ := migrationFileBySlug(t, sweepCapabilityFoldSlug, "up")
	err := f.db.Transaction(func(tx *gorm.DB) error {
		// The fold's own version first: a later rollback restores the columns its rollback reads.
		mustExec(t, tx, evidenceGuard.ReplaceAllString(testutil.ConcatenatedDownMigrationsFrom(t, uint64(version)+1), ""))
		mustExec(t, tx, evidenceGuard.ReplaceAllString(migrationBody(t, down), ""))
		var rolled []string
		if err := tx.Raw(`
			SELECT state.chain_asset_id::text || ' ' || state.sweep_enabled || ' ' ||
			       (SELECT count(*) FROM chain_sweep_policies AS policy WHERE policy.chain_asset_id = state.chain_asset_id)
			  FROM chain_asset_states AS state WHERE state.chain_asset_id IN (?, ?) ORDER BY 1`, f.assetID, token).
			Scan(&rolled).Error; err != nil {
			return err
		}
		want := []string{f.assetID.String() + " true 1", token.String() + " false 0"}
		if f.assetID.String() > token.String() {
			want = []string{token.String() + " false 0", f.assetID.String() + " true 1"}
		}
		if strings.Join(rolled, ",") != strings.Join(want, ",") {
			t.Errorf("rolled back the assets read %v, want %v", rolled, want)
		}
		mustExec(t, tx, migrationBody(t, up))
		var enabled int64
		if err := tx.Raw(`SELECT count(*) FROM chain_sweep_policies WHERE chain_asset_id = ? AND enabled`, f.assetID).
			Scan(&enabled).Error; err != nil || enabled != 1 {
			t.Errorf("upgraded again the native's row is enabled %d times (%v), want once", enabled, err)
		}
		return errRolledBack
	})
	if err != errRolledBack {
		t.Fatalf("the round trip: %v", err)
	}
}
