package schemaupgrade

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The worker appends incidents, the console acknowledges each once, and nothing else changes one.
func TestATreasuryIncidentIsAcknowledgedOnceAndOtherwiseImmutable(t *testing.T) {
	f := seedLiveFixture(t)
	transactionID := f.recordTransaction(t, f.db, "detected", tronHash())
	incidentID := uuid.New()
	insert := `
		INSERT INTO treasury_incidents (id, blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
		VALUES (?, ?, ?, ?, ?, -2.5, 'outside_outflow')
		ON CONFLICT (chain_transaction_id, chain_asset_id, kind) DO NOTHING`
	runtime, admin := testutil.PostgresRuntimeRole, testutil.PostgresAdminRole
	const xrplAccount = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	mustExec(t, f.db, `
		INSERT INTO xrpl_account_reserves (
			blockchain_id, account_address, xrp_balance_drops, owner_count,
			reserve_base_drops, reserve_increment_drops, observed_ledger
		) VALUES (?, ?, 25000000, 1, 10000000, 2000000, 100)`, f.blockchainID, xrplAccount)

	testutil.WithPostgresRole(t, f.db, runtime, func(db *gorm.DB) {
		if err := db.Exec(insert, incidentID, f.blockchainID, transactionID, f.walletID, f.assetID).Error; err != nil {
			t.Fatalf("the worker raises an incident: %v", err)
		}
		again := db.Exec(insert, uuid.New(), f.blockchainID, transactionID, f.walletID, f.assetID)
		if again.Error != nil || again.RowsAffected != 0 {
			t.Fatalf("a second raise = %d rows, %v; want the first incident kept", again.RowsAffected, again.Error)
		}
		testutil.RequireRefusal(t, db.Exec(`UPDATE treasury_incidents SET acknowledged_at = now(),
			acknowledged_by = 'worker', acknowledgement_reason = 'self' WHERE id = ?`, incidentID).Error,
			"42501", "permission denied", "the worker acknowledges")
		testutil.RequireRefusal(t, db.Exec(`UPDATE treasury_funding_gates SET opened_position = 0`).Error,
			"42501", "permission denied", "the worker moves a gate")
	})

	acknowledge := `UPDATE treasury_incidents SET acknowledged_at = clock_timestamp(), acknowledged_by = ?,
		acknowledgement_reason = ? WHERE id = ?`
	testutil.WithPostgresRole(t, f.db, admin, func(db *gorm.DB) {
		testutil.RequireRefusal(t, db.Exec(insert, uuid.New(), f.blockchainID, transactionID, f.walletID,
			f.assetID).Error, "42501", "permission denied", "the console raises an incident")
		testutil.RequireRefusal(t, db.Exec(`UPDATE treasury_incidents SET amount = 0 WHERE id = ?`, incidentID).Error,
			"42501", "permission denied", "the console edits an amount")
		testutil.RequireRefusal(t, db.Exec(`UPDATE treasury_incidents SET acknowledged_at = now() WHERE id = ?`,
			incidentID).Error, "23514", "ck_treasury_incidents_acknowledgement", "acknowledge with no one and no reason")
		testutil.RequireRefusal(t, db.Exec(acknowledge, "operator@example.test", " ", incidentID).Error,
			"23514", "ck_treasury_incidents_acknowledgement_reason", "acknowledge with a blank reason")
		if err := db.Exec(acknowledge, "operator@example.test", "the older deployment's key", incidentID).Error; err != nil {
			t.Fatalf("the console acknowledges: %v", err)
		}
		testutil.RequireRefusal(t, db.Exec(acknowledge, "someone-else", "again", incidentID).Error,
			"55000", "is already acknowledged", "acknowledge twice")
		testutil.RequireRefusal(t, db.Exec(`UPDATE treasury_incidents SET acknowledged_at = NULL,
			acknowledged_by = NULL, acknowledgement_reason = NULL WHERE id = ?`, incidentID).Error,
			"55000", "is already acknowledged", "withdraw an acknowledgement")
		// Migration 37: the console reads the gates, and never moves one.
		if err := db.Exec(`SELECT count(*) FROM treasury_funding_gates`).Error; err != nil {
			t.Fatalf("the console reads the gates: %v", err)
		}
		testutil.RequireRefusal(t, db.Exec(`UPDATE treasury_funding_gates SET opened_position = 0`).Error,
			"42501", "permission denied", "the console moves a gate")
		// Migration 38: the console reads the treasury's XRPL reading, whose reserve is the payout floor, and writes none.
		var floor int64
		if err := db.Raw(`
			SELECT reserve_base_drops + owner_count * reserve_increment_drops FROM xrpl_account_reserves
			 WHERE blockchain_id = ? AND account_address = ?`, f.blockchainID, xrplAccount).Row().Scan(&floor); err != nil {
			t.Fatalf("the console reads the XRPL reading: %v", err)
		}
		if floor != 12_000_000 {
			t.Fatalf("the console read a floor of %d drops, want 12000000", floor)
		}
		testutil.RequireRefusal(t, db.Exec(`
			INSERT INTO xrpl_account_reserves (
				blockchain_id, account_address, xrp_balance_drops, owner_count,
				reserve_base_drops, reserve_increment_drops, observed_ledger
			) VALUES (?, 'rN7n7otQDd6FczFgLdSqtcsAUxDkw6fzRH', 1, 0, 10000000, 2000000, 100)`, f.blockchainID).Error,
			"42501", "permission denied", "the console records a reading")
		testutil.RequireRefusal(t, db.Exec(`UPDATE xrpl_account_reserves SET owner_count = 0`).Error,
			"42501", "permission denied", "the console lowers the floor")
		testutil.RequireRefusal(t, db.Exec(`DELETE FROM xrpl_account_reserves`).Error,
			"42501", "permission denied", "the console deletes a reading")
	})

	// The owner holds every privilege, so what stops it is the guard.
	fresh := uuid.New()
	other := f.recordTransaction(t, f.db, "detected", tronHash())
	mustExec(t, f.db, insert, fresh, f.blockchainID, other, f.walletID, f.assetID)
	testutil.RequireRefusal(t, f.db.Exec(`UPDATE treasury_incidents SET amount = 0 WHERE id = ?`, fresh).Error,
		"55000", "may only be acknowledged", "rewrite an open incident")
	testutil.RequireRefusal(t, f.db.Exec(`UPDATE treasury_incidents SET amount = 0, acknowledged_at = now(),
		acknowledged_by = 'owner', acknowledgement_reason = 'cover' WHERE id = ?`, fresh).Error,
		"55000", "may only be acknowledged", "rewrite while acknowledging")
	testutil.RequireRefusal(t, f.db.Exec(`DELETE FROM treasury_incidents WHERE id = ?`, fresh).Error,
		"55000", "never deleted", "delete an incident")
}
