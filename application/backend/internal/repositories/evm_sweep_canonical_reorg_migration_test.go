package repositories_test

import (
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// TestEVMSweepReorgMigration30RoundTrip proves the reorg overlay can be applied
// and removed cleanly while no reorg evidence exists, and that the downgrade
// restores exactly migration 28's leg-execution domain.
func TestEVMSweepReorgMigration30RoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 30)
	for _, relation := range []string{
		"evm_sweep_canonical_reorg_cases",
		"evm_sweep_canonical_reorg_account_fences",
	} {
		if evmSweepRelationExists(t, db, relation) {
			t.Fatalf("%s survived migration 30 down", relation)
		}
	}
	if migration28StatusAccepted(t, db, "evm_sweep_leg_executions", "reorg_pending") {
		t.Fatal("leg execution 'reorg_pending' status survived migration 30 down")
	}
	// The downgrade must leave migration 28 intact, not roll it back too.
	if !migration28StatusAccepted(t, db, "evm_sweep_leg_executions", "settled") {
		t.Fatal("migration 30 down removed migration 28's settled status")
	}
	if !evmSweepRelationExists(t, db, "evm_sweep_transaction_links") {
		t.Fatal("migration 30 down removed migration 28's link table")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 30)
	for _, relation := range []string{
		"evm_sweep_canonical_reorg_cases",
		"evm_sweep_canonical_reorg_account_fences",
	} {
		if !evmSweepRelationExists(t, db, relation) {
			t.Fatalf("%s missing after migration 30 reapply", relation)
		}
	}
	if !migration28StatusAccepted(t, db, "evm_sweep_leg_executions", "reorg_pending") {
		t.Fatal("leg execution 'reorg_pending' status missing after migration 30 reapply")
	}
}

// TestEVMSweepReorgMigration30KeepsSweepingDisabled proves the overlay is inert:
// it grants no capability and leaves every reorg relation empty, because no Go
// owner can reach them yet.
func TestEVMSweepReorgMigration30KeepsSweepingDisabled(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)

	var enabled int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_asset_states
		 WHERE blockchain_id = ? AND sweep_enabled
	`, fixture.BlockchainID).Scan(&enabled).Error; err != nil {
		t.Fatal(err)
	}
	if enabled != 0 {
		t.Fatalf("migration 30 advertised %d sweep-enabled assets, want 0", enabled)
	}

	for _, check := range []struct {
		name  string
		query string
	}{
		{"reorg cases", `SELECT count(*) FROM evm_sweep_canonical_reorg_cases`},
		{"account fences", `SELECT count(*) FROM evm_sweep_canonical_reorg_account_fences`},
		{"reorg_pending legs", `SELECT count(*) FROM evm_sweep_leg_executions WHERE status = 'reorg_pending'`},
		{"sweep-fenced accounts", `SELECT count(*) FROM project_asset_accounts
			WHERE status_reason_code = 'evm_sweep_canonical_reorg'`},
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

// TestEVMSweepReorgMigration30RejectsUnbackedCase proves a case cannot be
// fabricated: it must cite a settled leg, that leg's own settlement link, and a
// transaction the chain actually reverted.
func TestEVMSweepReorgMigration30RejectsUnbackedCase(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	err := db.Exec(`
		INSERT INTO evm_sweep_canonical_reorg_cases (
			id, evm_sweep_leg_execution_id, project_id, blockchain_id,
			chain_asset_id, chain_transaction_id, signed_transaction_intent_id,
			transaction_link_id, fee_reservation_id, generation, tx_hash,
			source_address, destination_address, former_execution_status,
			former_transaction_state, former_inclusion_block_id,
			former_inclusion_position, former_inclusion_block_hash,
			detected_by, detected_at, created_at, updated_at
		) VALUES (
			gen_random_uuid(), ?, ?, ?, ?, ?, ?, ?, ?, 1,
			'0x' || repeat('a', 64),
			'0x' || repeat('1', 40), '0x' || repeat('2', 40),
			'settled', 'confirmed', ?, 1, 'block-hash',
			'reorg-test', now(), now(), now()
		)
	`, uuid.New(), outboundDefaultProjectID, uuid.New(), uuid.New(), uuid.New(),
		uuid.New(), uuid.New(), uuid.New(), uuid.New()).Error
	if err == nil {
		t.Fatal("a canonical reorg case with no settled leg was accepted")
	}
}

// TestEVMSweepReorgMigration30RefusesDowngradeWithEvidence proves the downgrade
// cannot silently restore a `settled` leg whose transaction left the chain.
func TestEVMSweepReorgMigration30RefusesDowngradeWithEvidence(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	account := createOutboundAccount(t, db, fixture, fixture.NativeAssetID)

	// A fenced account is the cheapest piece of reorg evidence to plant, and it
	// is exactly the state that must block a downgrade: an account frozen for a
	// sweep reorg with no case left to explain it would never thaw.
	if err := db.Exec(`
		UPDATE project_asset_accounts
		   SET status = 'frozen', status_reason_code = 'evm_sweep_canonical_reorg',
		       lock_version = lock_version + 1, updated_at = clock_timestamp()
		 WHERE id = ?
	`, account.ID).Error; err != nil {
		t.Fatalf("freeze account: %v", err)
	}

	teardown := testutil.ConcatenatedDownMigrationsFrom(t, 30)
	if err := db.Exec(teardown).Error; err == nil {
		t.Fatal("migration 30 downgrade succeeded while an account was fenced for it")
	}
}
