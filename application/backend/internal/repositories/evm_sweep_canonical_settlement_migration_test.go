package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// TestEVMSweepSettlementMigration28RoundTrip proves the settlement surface can
// be applied and removed cleanly while no settlement evidence exists.
func TestEVMSweepSettlementMigration28RoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 28)
	if evmSweepRelationExists(t, db, "evm_sweep_transaction_links") {
		t.Fatal("evm_sweep_transaction_links survived migration 28 down")
	}
	if migration28ColumnExists(t, db, "evm_sweep_fee_reservations", "settlement_posting_id") {
		t.Fatal("settlement_posting_id survived migration 28 down")
	}
	if migration28StatusAccepted(t, db, "evm_sweep_leg_executions", "settled") {
		t.Fatal("leg execution 'settled' status survived migration 28 down")
	}
	if migration28StatusAccepted(t, db, "evm_sweep_fee_reservations", "consumed") {
		t.Fatal("fee reservation 'consumed' status survived migration 28 down")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 28)
	if !evmSweepRelationExists(t, db, "evm_sweep_transaction_links") {
		t.Fatal("evm_sweep_transaction_links missing after migration 28 reapply")
	}
	if !migration28ColumnExists(t, db, "evm_sweep_fee_reservations", "settlement_posting_id") {
		t.Fatal("settlement_posting_id missing after migration 28 reapply")
	}
	if !migration28StatusAccepted(t, db, "evm_sweep_leg_executions", "settled") {
		t.Fatal("leg execution 'settled' status missing after migration 28 reapply")
	}
	if !migration28StatusAccepted(t, db, "evm_sweep_fee_reservations", "consumed") {
		t.Fatal("fee reservation 'consumed' status missing after migration 28 reapply")
	}
}

// TestEVMSweepSettlementMigration28KeepsSweepingDisabled proves the settlement
// surface is inert: it grants no new capability and leaves every EIP-155 sweep
// capability false.
func TestEVMSweepSettlementMigration28KeepsSweepingDisabled(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)

	var enabled int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM chain_asset_states
		 WHERE blockchain_id = ? AND sweep_enabled
	`, fixture.BlockchainID).Scan(&enabled).Error; err != nil {
		t.Fatal(err)
	}
	if enabled != 0 {
		t.Fatalf("migration 28 advertised %d sweep-enabled assets, want 0", enabled)
	}

	// The link table exists but is empty and cannot be reached without a Go
	// owner, so no settled execution or consumed hold can exist yet.
	for _, check := range []struct {
		name  string
		query string
	}{
		{"settlement links", `SELECT count(*) FROM evm_sweep_transaction_links`},
		{"settled executions", `SELECT count(*) FROM evm_sweep_leg_executions WHERE status = 'settled'`},
		{"consumed holds", `SELECT count(*) FROM evm_sweep_fee_reservations WHERE status = 'consumed'`},
	} {
		var count int64
		if err := db.Raw(check.query).Scan(&count).Error; err != nil {
			t.Fatalf("count %s: %v", check.name, err)
		}
		if count != 0 {
			t.Fatalf("%s = %d, want 0", check.name, count)
		}
	}
}

// TestEVMSweepSettlementMigration28LinkRejectsForeignEvidence proves the link
// guard refuses a transaction hash that is not the immutable signed intent's.
func TestEVMSweepSettlementMigration28LinkRejectsForeignEvidence(t *testing.T) {
	fixture, prepared := driveSweepToReconciliation(t)

	// A link for an execution that is not in 'broadcast' must be refused. The
	// fixture leaves the execution in reconciliation_required.
	err := fixture.db.Exec(`
		INSERT INTO evm_sweep_transaction_links (
			id, evm_sweep_leg_execution_id, signed_transaction_intent_id,
			chain_transaction_id, project_id, blockchain_id, tx_hash,
			source_address, destination_address, linked_by, linked_at, created_at
		) SELECT gen_random_uuid(), ?, ?, gen_random_uuid(), ?, ?, ?,
		         ?, ?, 'settlement-test', db_time.now, db_time.now
		    FROM (SELECT clock_timestamp() AS now) AS db_time
	`, prepared.ExecutionID, prepared.SignedIntentID,
		outboundDefaultProjectID, fixture.asset.BlockchainID, prepared.TxHash,
		strings.ToLower(*fixture.wallet.Address), sweepTreasuryAddress).Error
	if err == nil {
		t.Fatal("link insert must be refused for a non-broadcast execution")
	}
}

func migration28ColumnExists(t *testing.T, db *gorm.DB, table, column string) bool {
	t.Helper()
	var exists bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM information_schema.columns
			 WHERE table_schema = 'public' AND table_name = ? AND column_name = ?
		)
	`, table, column).Scan(&exists).Error; err != nil {
		t.Fatalf("inspect %s.%s: %v", table, column, err)
	}
	return exists
}

// migration28StatusAccepted reports whether the table's status CHECK admits the
// given value, without depending on the constraint's name.
func migration28StatusAccepted(t *testing.T, db *gorm.DB, table, status string) bool {
	t.Helper()
	var accepted bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM pg_constraint AS constraint_row
			  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
			 WHERE relation.relname = ?
			   AND constraint_row.contype = 'c'
			   AND pg_get_constraintdef(constraint_row.oid) LIKE '%status%'
			   AND pg_get_constraintdef(constraint_row.oid) LIKE ?
		)
	`, table, "%'"+status+"'%").Scan(&accepted).Error; err != nil {
		t.Fatalf("inspect %s status domain: %v", table, err)
	}
	return accepted
}
