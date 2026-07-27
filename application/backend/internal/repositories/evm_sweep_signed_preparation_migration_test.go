package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TestEVMSweepSignedPreparationMigration26SchemaAndRoundTrip proves migration 26
// materializes the durable pre-send execution schema and that its guarded down
// migration removes exactly those objects, restores the post-migration-25
// address-lane view and migration-12 nonce allocator, and re-applies cleanly.
func TestEVMSweepSignedPreparationMigration26SchemaAndRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	assertMigration26Schema(t, db)

	testutil.ApplyDownMigrationsFrom(t, db, 26)
	assertMigration26RemovedAndPost25Restored(t, db)

	testutil.ApplyUpMigrationsFrom(t, db, 26)
	assertMigration26Schema(t, db)
}

// TestEVMSweepSignedPreparationMigration26DownRefusesEvidence proves the guarded
// downgrade never erases money evidence: it refuses while the EVM sweep
// capability is enabled and while any leg-execution evidence exists.
func TestEVMSweepSignedPreparationMigration26DownRefusesEvidence(t *testing.T) {
	t.Run("enabled EVM capability", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := seedOutboundAssetFixture(t, db)
		ensureSweepFixtureEnabled(t, db, fixture)

		err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, 26)).Error
		})
		if postgresCode(err) != "55000" ||
			!strings.Contains(err.Error(), "EVM sweep capability is enabled") {
			t.Fatalf("enabled capability downgrade error = %v", err)
		}
		if !evmSweepRelationExists(t, db, "evm_sweep_leg_executions") {
			t.Fatal("refused down removed migration 26 evidence tables")
		}
	})

	t.Run("leg execution evidence", func(t *testing.T) {
		fixture := newMigration25NativeFixture(t, "1")
		if err := reserveMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatalf("seed reserved native item: %v", err)
		}
		seedMigration26LegExecution(t, fixture)
		disableSweepFixture(t, fixture.db, fixture.asset)

		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, 26)).Error
		})
		if postgresCode(err) != "55000" ||
			!strings.Contains(err.Error(), "leg execution evidence exists") {
			t.Fatalf("leg execution evidence downgrade error = %v", err)
		}
		if !evmSweepRelationExists(t, fixture.db, "evm_sweep_leg_executions") {
			t.Fatal("refused down removed retained leg-execution evidence")
		}
	})
}

// TestEVMSweepSignedPreparationMigration26KeepsCrossFamilyRowsPrivate proves
// cross-family serialization does not expose either family's raw money evidence
// to the other production identity. Both identities receive the bounded active
// lane projection instead.
func TestEVMSweepSignedPreparationMigration26KeepsCrossFamilyRowsPrivate(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole,
		func(runtime *gorm.DB) {
			var count int64
			if err := runtime.Raw(
				`SELECT count(*) FROM evm_sweep_nonce_allocations`,
			).Scan(&count).Error; postgresCode(err) != "42501" {
				t.Fatalf("runtime raw sweep-allocation read error = %v, want 42501", err)
			}
			if err := runtime.Raw(
				`SELECT count(*) FROM active_evm_nonce_lanes`,
			).Scan(&count).Error; err != nil {
				t.Fatalf("runtime cannot read bounded active nonce lanes: %v", err)
			}
		})

	testutil.WithPostgresRole(t, db, testutil.PostgresSweepWriter,
		func(writer *gorm.DB) {
			var count int64
			if err := writer.Raw(
				`SELECT count(*) FROM evm_nonce_allocations`,
			).Scan(&count).Error; postgresCode(err) != "42501" {
				t.Fatalf("sweep-writer raw withdrawal-allocation read error = %v, want 42501", err)
			}
			if err := writer.Raw(
				`SELECT count(*) FROM active_evm_nonce_lanes`,
			).Scan(&count).Error; err != nil {
				t.Fatalf("sweep writer cannot read bounded active nonce lanes: %v", err)
			}
		})
}

func seedMigration26LegExecution(t *testing.T, fixture migration25NativeFixture) {
	t.Helper()
	plan := fixture.plan
	item := fixture.item
	if err := fixture.db.Exec(`
		INSERT INTO evm_sweep_leg_executions (
			id, evm_sweep_item_id, session_id, project_id, blockchain_id,
			chain_asset_id, fee_reservation_id, native_plan_id, erc20_plan_id,
			erc20_plan_leg_id, plan_generation, leg_ordinal, kind,
			source_address, destination_address, status, lease_fencing_token,
			attempt_count, max_attempts, created_by, metadata
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, ?, 0, 'native_transfer',
			?, ?, 'queued', 0, 0, 20, 'migration26-test', '{}'::jsonb
		)
	`, uuid.New(), item.ID, item.SessionID, item.ProjectID, item.BlockchainID,
		plan.ChainAssetID, fixture.reservation.ID, plan.ID, plan.PlanGeneration,
		plan.SourceAddress, plan.DestinationAddress).Error; err != nil {
		t.Fatalf("seed migration 26 leg execution: %v", err)
	}
}

func assertMigration26Schema(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, relation := range []string{
		"evm_sweep_leg_executions",
		"evm_sweep_nonce_allocations",
		"evm_sweep_signed_transaction_intents",
		"evm_sweep_broadcast_attempts",
		"evm_sweep_reconciliation_cases",
		"active_evm_nonce_lanes",
	} {
		if !evmSweepRelationExists(t, db, relation) {
			t.Fatalf("migration 26 relation %s is missing", relation)
		}
	}
	for _, constraint := range []string{
		"uq_evm_sweep_items_execution_identity",
		"uq_evm_sweep_fee_res_execution_identity",
		"uq_evm_sweep_native_execution_plan",
		"uq_evm_sweep_erc20_execution_plan",
		"uq_evm_sweep_erc20_execution_leg",
		"uq_evm_sweep_leg_executions_project_identity",
		"uq_evm_sweep_nonce_allocations_generation_identity",
		"uq_evm_sweep_signed_intents_allocation",
		"uq_evm_sweep_reconciliation_intent",
	} {
		if !evmSweepConstraintExists(t, db, constraint) {
			t.Fatalf("migration 26 constraint %s is missing", constraint)
		}
	}
	for _, routine := range []string{
		"public.guard_evm_outbound_nonce_family()",
		"public.allocate_evm_sweep_account_nonce()",
		"public.protect_evm_sweep_nonce_allocation()",
		"public.validate_new_evm_sweep_leg_execution()",
		"public.validate_new_evm_sweep_signed_intent()",
		"public.reject_evm_sweep_signed_intent_mutation()",
		"public.assert_evm_sweep_execution_parent_consistency(uuid)",
		"public.check_evm_sweep_execution_parent_consistency()",
		"public.protect_evm_sweep_leg_execution()",
		"public.protect_evm_sweep_broadcast_attempt()",
		"public.validate_new_evm_sweep_broadcast_attempt()",
		"public.validate_new_evm_sweep_reconciliation_case()",
		"public.protect_evm_sweep_reconciliation_case()",
	} {
		if !migration26RoutineExists(t, db, routine) {
			t.Fatalf("migration 26 routine %s is missing", routine)
		}
	}
	if strings.Contains(
		migration26FunctionDef(t, db, "public.allocate_evm_account_nonce()"),
		"evm_sweep_nonce_allocations",
	) {
		t.Fatal("migration 26 rewrote the migration-12 withdrawal nonce allocator")
	}
	guardDef := migration26FunctionDef(
		t, db, "public.guard_evm_outbound_nonce_family()",
	)
	if !strings.Contains(guardDef, "evm_nonce_allocations") ||
		!strings.Contains(guardDef, "evm_sweep_nonce_allocations") {
		t.Fatal("migration 26 cross-family guard does not inspect both allocation families")
	}
	if !strings.Contains(
		migration26ViewDef(t, db, "active_evm_address_lanes"),
		"evm_sweep_nonce_allocations",
	) {
		t.Fatal("migration 26 did not extend active_evm_address_lanes with the sweep nonce lane")
	}
	if !migration26SweepWriterHasNonceStateSelect(t, db) {
		t.Fatal("migration 26 did not grant the sweep writer nonce-state visibility")
	}
	if migration26SweepWriterHasSelect(t, db, "evm_nonce_allocations") {
		t.Fatal("migration 26 exposed withdrawal allocations to the sweep writer")
	}
	if migration26RoleHasSelect(
		t, db, testutil.PostgresRuntimeRole, "evm_sweep_nonce_allocations",
	) {
		t.Fatal("migration 26 exposed sweep allocations to the runtime role")
	}
}

func assertMigration26RemovedAndPost25Restored(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, relation := range []string{
		"evm_sweep_leg_executions",
		"evm_sweep_nonce_allocations",
		"evm_sweep_signed_transaction_intents",
		"evm_sweep_broadcast_attempts",
		"evm_sweep_reconciliation_cases",
		"active_evm_nonce_lanes",
	} {
		if evmSweepRelationExists(t, db, relation) {
			t.Fatalf("migration 26 down retained %s", relation)
		}
	}
	for _, constraint := range []string{
		"uq_evm_sweep_items_execution_identity",
		"uq_evm_sweep_fee_res_execution_identity",
		"uq_evm_sweep_native_execution_plan",
		"uq_evm_sweep_erc20_execution_plan",
		"uq_evm_sweep_erc20_execution_leg",
	} {
		if evmSweepConstraintExists(t, db, constraint) {
			t.Fatalf("migration 26 down retained constraint %s", constraint)
		}
	}
	for _, routine := range []string{
		"public.guard_evm_outbound_nonce_family()",
		"public.allocate_evm_sweep_account_nonce()",
		"public.validate_new_evm_sweep_leg_execution()",
		"public.assert_evm_sweep_execution_parent_consistency(uuid)",
		"public.check_evm_sweep_execution_parent_consistency()",
		"public.validate_new_evm_sweep_reconciliation_case()",
	} {
		if migration26RoutineExists(t, db, routine) {
			t.Fatalf("migration 26 down retained routine %s", routine)
		}
	}
	if !evmSweepRelationExists(t, db, "active_evm_address_lanes") {
		t.Fatal("migration 26 down dropped the post-25 address-lane view")
	}
	if strings.Contains(
		migration26ViewDef(t, db, "active_evm_address_lanes"),
		"evm_sweep_nonce_allocations",
	) {
		t.Fatal("migration 26 down did not restore the migration-25 address-lane view")
	}
	if strings.Contains(
		migration26FunctionDef(t, db, "public.allocate_evm_account_nonce()"),
		"evm_sweep_nonce_allocations",
	) {
		t.Fatal("migration 26 down did not restore the migration-12 nonce allocator")
	}
	if migration26SweepWriterHasNonceStateSelect(t, db) {
		t.Fatal("migration 26 down retained the sweep-writer nonce-state grant")
	}
	if migration26SweepWriterHasSelect(t, db, "evm_nonce_allocations") {
		t.Fatal("migration 26 down retained the sweep-writer withdrawal-allocation grant")
	}
}

func migration26RoutineExists(t *testing.T, db *gorm.DB, signature string) bool {
	t.Helper()
	var exists bool
	if err := db.Raw("SELECT to_regprocedure(?) IS NOT NULL", signature).
		Scan(&exists).Error; err != nil {
		t.Fatalf("probe routine %s: %v", signature, err)
	}
	return exists
}

func migration26FunctionDef(t *testing.T, db *gorm.DB, signature string) string {
	t.Helper()
	var def string
	if err := db.Raw("SELECT pg_get_functiondef(?::regprocedure)", signature).
		Scan(&def).Error; err != nil {
		t.Fatalf("read function def %s: %v", signature, err)
	}
	return def
}

func migration26ViewDef(t *testing.T, db *gorm.DB, view string) string {
	t.Helper()
	var def string
	if err := db.Raw("SELECT pg_get_viewdef(?::regclass, true)", "public."+view).
		Scan(&def).Error; err != nil {
		t.Fatalf("read view def %s: %v", view, err)
	}
	return def
}

func migration26SweepWriterHasNonceStateSelect(t *testing.T, db *gorm.DB) bool {
	t.Helper()
	return migration26SweepWriterHasSelect(t, db, "evm_account_nonce_states")
}

func migration26SweepWriterHasSelect(
	t *testing.T,
	db *gorm.DB,
	table string,
) bool {
	t.Helper()
	return migration26RoleHasSelect(
		t, db, testutil.PostgresSweepWriter, table,
	)
}

func migration26RoleHasSelect(
	t *testing.T,
	db *gorm.DB,
	role string,
	table string,
) bool {
	t.Helper()
	var count int64
	if err := db.Raw(`
		SELECT count(*)
		  FROM information_schema.role_table_grants
		 WHERE table_schema = 'public'
		   AND table_name = ?
		   AND grantee = ?
		   AND privilege_type = 'SELECT'
	`, table, role).Scan(&count).Error; err != nil {
		t.Fatalf("probe %s %s grant: %v", role, table, err)
	}
	return count > 0
}
