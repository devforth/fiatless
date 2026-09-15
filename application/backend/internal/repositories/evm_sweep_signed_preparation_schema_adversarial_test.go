package repositories_test

import (
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5/pgconn"
	"strings"
	"testing"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestEVMSweepSignedIntentBindsOneAllocationGeneration(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	state := createCrossFamilyNonceState(t, fixture, "7")
	allocationID := uuid.New()

	var allocated crossFamilyAllocatedNonce
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresSweepWriter,
		func(writer *gorm.DB) {
			var err error
			allocated, err = insertCrossFamilySweepAllocation(
				writer, fixture, state.ID, allocationID,
			)
			if err != nil {
				t.Fatalf("seed sweep allocation: %v", err)
			}

			err = insertSyntheticSweepIntent(
				writer, fixture, allocationID, allocated.Nonce, 2, "a",
			)
			if postgresCode(err) != "23503" {
				t.Fatalf("mismatched allocation generation error = %v, want 23503", err)
			}

			err = writer.Transaction(func(tx *gorm.DB) error {
				if err := insertSyntheticSweepIntent(
					tx, fixture, allocationID, allocated.Nonce, 1, "b",
				); err != nil {
					return fmt.Errorf("insert first exact intent: %w", err)
				}
				return insertSyntheticSweepIntent(
					tx, fixture, allocationID, allocated.Nonce, 1, "c",
				)
			})
			if postgresCode(err) != "23505" {
				t.Fatalf("second intent for allocation error = %v, want 23505", err)
			}
		})

	var intents int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE evm_sweep_nonce_allocation_id = ?
	`, allocationID).Scan(&intents).Error; err != nil {
		t.Fatal(err)
	}
	if intents != 0 {
		t.Fatalf("rolled-back duplicate-intent transaction retained %d rows", intents)
	}
}

func TestEVMSweepReconciliationBindsProjectAndOneIntent(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	)
	if err != nil {
		t.Fatalf("prepare signed attempt: %v", err)
	}

	foreignProjectID := uuid.New()
	if err := fixture.db.Exec(`
		INSERT INTO projects (id, slug, name)
		VALUES (?, ?, 'Foreign reconciliation project')
	`, foreignProjectID, "foreign-reconciliation-"+foreignProjectID.String()).Error; err != nil {
		t.Fatalf("seed foreign project: %v", err)
	}

	var foreignErr error
	var duplicateErr error
	caseID := uuid.New()
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresSweepWriter,
		func(writer *gorm.DB) {
			foreignErr = writer.Transaction(func(tx *gorm.DB) error {
				return transitionPreparedAttemptToReconciliation(
					tx, uuid.New(), foreignProjectID, fixture, *prepared,
				)
			})
			if foreignErr == nil {
				t.Fatal("foreign-project reconciliation case was accepted")
			}
			if err := writer.Transaction(func(tx *gorm.DB) error {
				return transitionPreparedAttemptToReconciliation(
					tx, caseID, fixture.item.ProjectID, fixture, *prepared,
				)
			}); err != nil {
				t.Fatalf("insert exact reconciliation case: %v", err)
			}
			duplicateErr = insertSweepReconciliationCase(
				writer, uuid.New(), fixture.item.ProjectID, fixture,
				prepared.SignedIntentID, prepared.BroadcastAttemptID,
			)
		})
	if code := postgresCode(foreignErr); code != "23514" && code != "23503" {
		t.Fatalf("foreign-project reconciliation error = %v", foreignErr)
	}
	if postgresCode(duplicateErr) != "23505" {
		t.Fatalf("second reconciliation case error = %v, want 23505", duplicateErr)
	}

	var persisted struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := fixture.db.Raw(`
		SELECT id FROM evm_sweep_reconciliation_cases
		 WHERE signed_transaction_intent_id = ?
	`, prepared.SignedIntentID).Scan(&persisted).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.ID != caseID {
		t.Fatalf("persisted reconciliation case = %s, want %s", persisted.ID, caseID)
	}
}

func transitionPreparedAttemptToReconciliation(
	db *gorm.DB,
	caseID uuid.UUID,
	projectID uuid.UUID,
	fixture preparedFixture,
	prepared evmsweep.PreparedSweepAttempt,
) error {
	if err := db.Exec(`
		UPDATE evm_sweep_broadcast_attempts
		   SET status = 'ambiguous',
		       safe_error_code = 'ambiguous_send',
		       safe_context =
		           '{"exact_persisted_bytes":true,"phase":"ambiguous","send_outcome":"unknown"}'::jsonb,
		       completed_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'started'
	`, prepared.BroadcastAttemptID).Error; err != nil {
		return err
	}
	if err := db.Exec(`
		UPDATE evm_sweep_nonce_allocations
		   SET status = 'reconciliation_required',
		       updated_at = clock_timestamp()
		 WHERE id = ?
	`, prepared.NonceAllocationID).Error; err != nil {
		return err
	}
	if err := db.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'reconciliation_required',
		       lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ?
	`, fixture.lease.ExecutionID).Error; err != nil {
		return err
	}
	return insertSweepReconciliationCase(
		db, caseID, projectID, fixture,
		prepared.SignedIntentID, prepared.BroadcastAttemptID,
	)
}

func TestEVMSweepSignedPreparationProductionACLsRejectRawAuthority(t *testing.T) {
	fixture := newPreparedNativeFixture(t)

	// The console identity still may not read a signed intent: it carries the
	// raw signed transaction, and AdminForth has no business with it.
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresAdminRole, func(db *gorm.DB) {
		var count int64
		err := db.Raw(`
			SELECT count(*) FROM evm_sweep_signed_transaction_intents
		`).Scan(&count).Error
		if postgresCode(err) != "42501" {
			t.Fatalf("%s signed-intent read error = %v, want 42501",
				testutil.PostgresAdminRole, err)
		}
	})

	// The RUNTIME must read it -- version 23. It is the role the signing lane
	// actually runs as (docs/adr/0007's SET ROLE capability role was never
	// built: nothing calls SET ROLE, the membership is revoked at bootstrap,
	// and the role is NOLOGIN), so withholding this is what kept the lane from
	// working at all. What it still may not do is erase: asserted below.
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		var count int64
		if err := db.Raw(`
			SELECT count(*) FROM evm_sweep_signed_transaction_intents
		`).Scan(&count).Error; err != nil {
			t.Fatalf("%s cannot read signed intents, so it cannot sweep: %v",
				testutil.PostgresRuntimeRole, err)
		}
		err := db.Session(&gorm.Session{NewDB: true}).Exec(`
			DELETE FROM evm_sweep_signed_transaction_intents WHERE false
		`).Error
		if postgresCode(err) != "42501" {
			t.Fatalf("%s deleted signed-intent evidence, error = %v, want 42501",
				testutil.PostgresRuntimeRole, err)
		}
	})

	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresSweepWriter,
		func(writer *gorm.DB) {
			err := writer.Exec(`
				UPDATE evm_sweep_leg_executions
				   SET max_attempts = max_attempts + 1
				 WHERE id = ?
			`, fixture.lease.ExecutionID).Error
			if postgresCode(err) != "42501" {
				t.Fatalf("writer max-attempt mutation error = %v, want 42501", err)
			}

			err = writer.Exec(`
				UPDATE evm_sweep_leg_executions
				   SET lease_fencing_token = lease_fencing_token + 1,
				       updated_at = clock_timestamp()
				 WHERE id = ?
			`, fixture.lease.ExecutionID).Error
			if postgresCode(err) != "40001" {
				t.Fatalf("writer raw fence mutation error = %v, want 40001", err)
			}
		})

	for _, signature := range []string{
		"guard_evm_outbound_nonce_family()",
		"check_evm_sweep_execution_parent_consistency()",
		"assert_evm_sweep_execution_parent_consistency(uuid)",
	} {
		var allowed bool
		if err := fixture.db.Raw(`
			SELECT has_function_privilege(?, ?::regprocedure, 'EXECUTE')
		`, testutil.PostgresSweepWriter, "public."+signature).Scan(&allowed).Error; err != nil {
			t.Fatalf("probe %s ACL: %v", signature, err)
		}
		if allowed {
			t.Fatalf("sweep writer can directly execute internal routine %s", signature)
		}
	}
}

func TestEVMSweepSignedPreparationDefinerBoundariesAreClosed(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	for _, signature := range []string{
		"public.guard_evm_outbound_nonce_family()",
		"public.check_evm_sweep_execution_parent_consistency()",
	} {
		var boundary struct {
			OwnedBySchemaOwner bool `gorm:"column:owned_by_schema_owner"`
			SecurityDefiner    bool `gorm:"column:security_definer"`
			FixedSearchPath    bool `gorm:"column:fixed_search_path"`
			PublicExecute      bool `gorm:"column:public_execute"`
		}
		result := db.Raw(`
			SELECT owner.rolname = 'fiatless_schema_owner'
			           AS owned_by_schema_owner,
			       routine.prosecdef AS security_definer,
			       COALESCE(
			           'search_path=pg_catalog, public' =
			               ANY (routine.proconfig),
			           false
			       ) AS fixed_search_path,
			       EXISTS (
			           SELECT 1
			             FROM aclexplode(
			                 COALESCE(
			                     routine.proacl,
			                     acldefault('f', routine.proowner)
			                 )
			             ) AS acl
			            WHERE acl.grantee = 0
			              AND acl.privilege_type = 'EXECUTE'
			       ) AS public_execute
			  FROM pg_proc AS routine
			  JOIN pg_roles AS owner ON owner.oid = routine.proowner
			 WHERE routine.oid = ?::regprocedure
		`, signature).Scan(&boundary)
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("load definer boundary %s: rows=%d err=%v",
				signature, result.RowsAffected, result.Error)
		}
		if !boundary.OwnedBySchemaOwner || !boundary.SecurityDefiner ||
			!boundary.FixedSearchPath || boundary.PublicExecute {
			t.Fatalf("unsafe definer boundary %s: %+v", signature, boundary)
		}
		for _, role := range []string{
			testutil.PostgresRuntimeRole,
			testutil.PostgresAdminRole,
			testutil.PostgresSweepWriter,
		} {
			var allowed bool
			if err := db.Raw(`
				SELECT has_function_privilege(?, ?::regprocedure, 'EXECUTE')
			`, role, signature).Scan(&allowed).Error; err != nil {
				t.Fatalf("probe %s %s ACL: %v", role, signature, err)
			}
			if allowed {
				t.Fatalf("%s can directly execute internal definer %s", role, signature)
			}
		}
	}
}

func TestEVMSweepExecutionRejectsNonQueuedInitialState(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	err := fixture.db.Exec(`
		INSERT INTO evm_sweep_leg_executions (
			id, evm_sweep_item_id, session_id, project_id, blockchain_id,
			chain_asset_id, fee_reservation_id, native_plan_id,
			plan_generation, leg_ordinal, kind, source_address,
			destination_address, status, lease_owner, lease_acquired_at,
			lease_expires_at, lease_fencing_token, attempt_count,
			max_attempts, last_attempt_at, created_by
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 'native_transfer', ?, ?,
			'signing', 'forged-owner', clock_timestamp(),
			clock_timestamp() + INTERVAL '1 minute', 1, 1, 20,
			clock_timestamp(), 'forged-owner'
		)
	`, uuid.New(), fixture.item.ID, fixture.item.SessionID,
		fixture.item.ProjectID, fixture.item.BlockchainID,
		fixture.plan.ChainAssetID, fixture.reservation.ID, fixture.plan.ID,
		fixture.plan.PlanGeneration, fixture.plan.SourceAddress,
		fixture.plan.DestinationAddress).Error
	if postgresCode(err) != "23514" {
		t.Fatalf("non-queued initial execution error = %v, want 23514", err)
	}
}

func insertSyntheticSweepIntent(
	db *gorm.DB,
	fixture preparedFixture,
	allocationID uuid.UUID,
	nonce string,
	generation int64,
	hashNibble string,
) error {
	return db.Exec(`
		INSERT INTO evm_sweep_signed_transaction_intents (
			id, evm_sweep_leg_execution_id, evm_sweep_nonce_allocation_id,
			evm_sweep_item_id, blockchain_id, signing_generation,
			execution_fencing_token, protocol, protocol_identity, tx_hash,
			signed_transaction_bytes, signed_transaction_sha256, serializer,
			signer_key_reference, signer_key_version, signed_by, signed_at
		) VALUES (
			?, ?, ?, ?, ?, ?, ?, 'evm',
			jsonb_build_object('nonce', ?::text, 'from_address', ?::text),
			'0x' || repeat(?, 64),
			decode(repeat(?, 2), 'hex'),
			decode(repeat(?, 64), 'hex'),
			'adversarial-fixture-v1', 'local://adversarial',
			'version-1', ?, clock_timestamp()
		)
	`, uuid.New(), fixture.lease.ExecutionID, allocationID,
		fixture.item.ID, fixture.asset.BlockchainID, generation,
		fixture.lease.FencingToken, nonce, fixture.lease.SourceAddress,
		hashNibble, hashNibble, hashNibble, fixture.lease.Owner).Error
}

func insertSweepReconciliationCase(
	db *gorm.DB,
	caseID uuid.UUID,
	projectID uuid.UUID,
	fixture preparedFixture,
	intentID uuid.UUID,
	attemptID uuid.UUID,
) error {
	return db.Exec(`
		INSERT INTO evm_sweep_reconciliation_cases (
			id, project_id, blockchain_id, evm_sweep_leg_execution_id,
			signed_transaction_intent_id, broadcast_attempt_id, generation,
			reason_code, status, attempt_count, max_attempts,
			next_attempt_at, lease_fencing_token, created_by
		) VALUES (
			?, ?, ?, ?, ?, ?, 1, 'ambiguous_send', 'pending', 0, 20,
			clock_timestamp(), 0, 'reconciliation-test'
		)
	`, caseID, projectID, fixture.asset.BlockchainID,
		fixture.lease.ExecutionID, intentID, attemptID).Error
}

// TestEVMSweepSignedIntentRequiresItsNonceAllocation is the behaviour behind the
// old nullability probe: the signed intent's allocation is the broadcast barrier,
// and a row without one is refused by validate_new_evm_sweep_signed_intent by
// name before the column's NOT NULL is ever reached.
func TestEVMSweepSignedIntentRequiresItsNonceAllocation(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresSweepWriter,
		func(writer *gorm.DB) {
			err := writer.Exec(`
				INSERT INTO evm_sweep_signed_transaction_intents (
					id, evm_sweep_leg_execution_id, evm_sweep_nonce_allocation_id,
					evm_sweep_item_id, blockchain_id, signing_generation,
					execution_fencing_token, protocol, protocol_identity, tx_hash,
					signed_transaction_bytes, signed_transaction_sha256, serializer,
					signer_key_reference, signer_key_version, signed_by, signed_at
				) VALUES (
					?, ?, NULL, ?, ?, 1, ?, 'evm',
					jsonb_build_object('nonce', '0', 'from_address', ?::text),
					'0x' || repeat('d', 64), decode(repeat('d', 2), 'hex'),
					decode(repeat('d', 64), 'hex'), 'adversarial-fixture-v1',
					'local://adversarial', 'version-1', ?, clock_timestamp()
				)`, uuid.New(), fixture.lease.ExecutionID, fixture.item.ID,
				fixture.asset.BlockchainID, fixture.lease.FencingToken,
				fixture.lease.SourceAddress, fixture.lease.Owner).Error
			var postgresError *pgconn.PgError
			if !errors.As(err, &postgresError) || postgresError.Code != "23514" ||
				!strings.Contains(postgresError.Message, "requires its live immutable nonce allocation") {
				t.Fatalf("intent without allocation error = %v, want 23514 naming the allocation rule", err)
			}
		})
}
