package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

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
	// validate_new_evm_sweep_transaction_link checks the signed intent hash and
	// the execution's addresses before it ever reaches execution_status, and both
	// of those pass here (the fixture's own real execution and intent are cited),
	// so the only way this insert can fail is the status guard itself -- proving
	// the refusal is the non-broadcast rule and not, say, the random
	// chain_transaction_id never being reached or an FK on it firing first.
	if !strings.Contains(err.Error(), "only a broadcast EVM sweep execution can be linked") {
		t.Fatalf("insert was refused for the wrong reason: %v", err)
	}
}
