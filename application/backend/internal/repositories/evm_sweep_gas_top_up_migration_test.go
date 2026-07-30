package repositories_test

import (
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// TestEVMSweepGasTopUpMigration33RoundTrip proves the two-leg execution surface
// applies and removes cleanly while no top-up evidence exists.
// TestEVMSweepGasTopUpAcceptsExactlyTheThreeShippedLegKinds replaces the
// migration-33 round trip.
//
// That test proved the three kinds by rolling version 33 back and forward. The
// half worth keeping is not the transition but the destination: this deployment
// executes exactly three leg kinds, and a fourth spelling must not be storable.
// The old test never asserted that last part — a down/up pair cannot — so this is
// a strictly stronger statement of the same property, against the live schema.
func TestEVMSweepGasTopUpAcceptsExactlyTheThreeShippedLegKinds(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	if !evmSweepRelationExists(t, db, "evm_sweep_fee_settlements") {
		t.Fatal("evm_sweep_fee_settlements is missing from the baseline")
	}
	for _, kind := range []string{"native_transfer", "token_transfer", "gas_top_up"} {
		if !migration33KindAccepted(t, db, kind) {
			t.Fatalf("%s is not an accepted leg kind", kind)
		}
	}
	// Without this the assertion above passes against a CHECK that was dropped
	// entirely, which is exactly how a constraint test goes quietly vacuous.
	for _, kind := range []string{"gas_topup", "GAS_TOP_UP", "sweep", ""} {
		if migration33KindAccepted(t, db, kind) {
			t.Fatalf("leg kind %q is storable; the kind CHECK is not closed", kind)
		}
	}
}

// TestEVMSweepGasTopUpMigration33NarrowsTheERC20PlanKey proves the address
// columns left the foreign key. They had to: that key pinned every ERC-20
// execution to source→treasury, which is the exact opposite of the direction a
// gas top-up runs, so under it the top-up was unrepresentable.
func TestEVMSweepGasTopUpMigration33NarrowsTheERC20PlanKey(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	definition := migration33ConstraintDefinition(
		t, db, "evm_sweep_leg_executions", "fk_evm_sweep_leg_executions_erc20_plan")
	if definition == "" {
		t.Fatal("the ERC-20 plan foreign key is missing")
	}
	for _, column := range []string{"source_address", "destination_address"} {
		if containsColumn(definition, column) {
			t.Fatalf("foreign key still pins %s: %s", column, definition)
		}
	}
	// Everything else it carried must remain, or an execution could name a
	// plan belonging to another item, network or generation.
	for _, column := range []string{
		"erc20_plan_id", "evm_sweep_item_id", "blockchain_id",
		"chain_asset_id", "plan_generation",
	} {
		if !containsColumn(definition, column) {
			t.Fatalf("foreign key dropped %s: %s", column, definition)
		}
	}
}

// TestEVMSweepGasTopUpMigration33KeepsSweepingDisabled proves the surface is
// inert. It adds the ability to execute a two-leg sweep and grants no project
// the right to run one.
func TestEVMSweepGasTopUpMigration33KeepsSweepingDisabled(t *testing.T) {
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
		t.Fatalf("sweep-enabled assets = %d, want none", enabled)
	}
}

func migration33KindAccepted(t *testing.T, db *gorm.DB, kind string) bool {
	t.Helper()
	var accepted bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM pg_constraint AS constraint_row
			  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
			 WHERE relation.relname = 'evm_sweep_leg_executions'
			   AND constraint_row.contype = 'c'
			   AND pg_get_constraintdef(constraint_row.oid) LIKE '%kind%'
			   AND pg_get_constraintdef(constraint_row.oid) NOT LIKE '%native_plan_id%'
			   AND pg_get_constraintdef(constraint_row.oid) LIKE ?
		)
	`, "%'"+kind+"'%").Scan(&accepted).Error; err != nil {
		t.Fatalf("inspect leg execution kind domain: %v", err)
	}
	return accepted
}

func migration33ConstraintDefinition(
	t *testing.T, db *gorm.DB, table, constraint string,
) string {
	t.Helper()
	var definition string
	if err := db.Raw(`
		SELECT COALESCE(pg_get_constraintdef(constraint_row.oid), '')
		  FROM pg_constraint AS constraint_row
		  JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
		 WHERE relation.relname = ? AND constraint_row.conname = ?
	`, table, constraint).Scan(&definition).Error; err != nil {
		t.Fatalf("inspect %s.%s: %v", table, constraint, err)
	}
	return definition
}

// containsColumn matches a column name on word boundaries so destination_address
// cannot be mistaken for source_address, or plan_id for erc20_plan_id.
func containsColumn(definition, column string) bool {
	for index := 0; index+len(column) <= len(definition); index++ {
		if definition[index:index+len(column)] != column {
			continue
		}
		if index > 0 && isIdentifierByte(definition[index-1]) {
			continue
		}
		if index+len(column) < len(definition) &&
			isIdentifierByte(definition[index+len(column)]) {
			continue
		}
		return true
	}
	return false
}

func isIdentifierByte(character byte) bool {
	return character == '_' ||
		character >= 'a' && character <= 'z' ||
		character >= 'A' && character <= 'Z' ||
		character >= '0' && character <= '9'
}
