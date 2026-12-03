package schemaupgrade

import (
	"errors"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

const revisionPinTrim = "_a_revision_pins_only_decoders_and_unread_columns_leave."

// The trim's rollback on a populated install, a settled payout among its rows: every column it restores is filled
// from what stayed, and the upgrade runs again on that data.
func TestTheRevisionPinTrimRollsBackAPopulatedInstall(t *testing.T) {
	f := seedPaymentFixture(t, "tron", "2b6653dc", "TRevisionPinTrimTreasury000000001", "TRevisionPinTrimDeposit0000000002")
	f.confirmedPayout(t, f.assetID, "0.5", "2026-11-20T00:00:00Z")
	down, version := migrationFileBySlug(t, revisionPinTrim, "down")
	up, _ := migrationFileBySlug(t, revisionPinTrim, "up")
	err := f.db.Transaction(func(tx *gorm.DB) error {
		// The trim's own version first: a later rollback restores the columns its rollback reads.
		mustExec(t, tx, evidenceGuard.ReplaceAllString(testutil.ConcatenatedDownMigrationsFrom(t, uint64(version)+1), ""))
		mustExec(t, tx, evidenceGuard.ReplaceAllString(migrationBody(t, down), ""))
		var restored struct {
			Payouts, Requested, States, Revisions, Identities, Heads int64
		}
		if err := tx.Raw(`
			SELECT (SELECT count(*) FROM withdrawals WHERE blockchain_id = @b AND allowlist_revision = 1) AS payouts,
			       (SELECT count(*) FROM deposit_wallet_requested_assets WHERE blockchain_id = @b AND allowlist_revision = 1)
			           AS requested,
			       (SELECT count(*) FROM chain_asset_states WHERE blockchain_id = @b AND allowlist_revision = 1) AS states,
			       (SELECT count(*) FROM asset_allowlist_revisions
			         WHERE blockchain_id = @b AND asset_count = jsonb_array_length(manifest)) AS revisions,
			       (SELECT count(*) FROM chain_runtime_identities WHERE blockchain_id = @b AND created_at = activated_at)
			           AS identities,
			       (SELECT count(*) FROM confirmation_policy_heads AS head
			          JOIN confirmation_policies AS policy ON policy.id = head.policy_id
			         WHERE head.blockchain_id = @b AND head.activated_by = policy.created_by
			           AND head.activation_reason = policy.change_reason) AS heads`,
			map[string]any{"b": f.blockchainID}).Scan(&restored).Error; err != nil {
			return err
		}
		if restored.Payouts != 1 || restored.Requested != 1 || restored.States != 1 || restored.Revisions != 1 ||
			restored.Identities != 1 || restored.Heads != 1 {
			t.Errorf("the rollback restored %+v, want one of each filled from what stayed", restored)
		}
		mustExec(t, tx, migrationBody(t, up))
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("the rollback and upgrade again: %v", err)
	}
}
