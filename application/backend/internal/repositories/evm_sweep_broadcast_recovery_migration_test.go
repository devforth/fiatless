package repositories_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestTheBroadcastRecoverySchemaIsInstalled(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	assertMigration27Schema(t, db)
}

// The migration-27 "restores the exact migration 26 catalog" test stood here. It
// applied 26, snapshotted the catalog, applied 27, rolled 27 back, and compared. That
// is a statement about a boundary between two versions that no longer exist. The
// destination it verified — the attempt-result and reconciliation columns, the status
// and result CHECKs, the one-attempt-per-fence unique index, the two SECURITY DEFINER
// routines and the sweep writer's grants — is what assertMigration27Schema asserts
// against the live schema, above.

// The migration-27 "keeps prepared evidence" test stood here. What it checked —
// that a prepared-but-unsent attempt is status "started" with phase
// "prepared_no_send" — is asserted against the live schema by a real
// PrepareSignedAttempt in evm_sweep_signed_preparation_test.go, and the pairing of
// status to phase is enforced by ck_evm_sweep_broadcast_attempts_result rather than
// by any migration. The rest of it was version 27's own down/up, which is gone.

// The sweep writer is the trusted money authority. These checks prove it
// cannot commit a partial outcome; they do not pretend that SQL can distinguish
// the production owner from arbitrary coordinated SQL under the same role.
func TestEVMSweepBroadcastRecoveryMigration27RejectsWriterSplitStates(
	t *testing.T,
) {
	t.Run("terminal and split parent states", func(t *testing.T) {
		fixture := newPreparedNativeFixture(t)
		prepared := prepareMigration27Attempt(t, fixture)

		testutil.WithPostgresRole(
			t, fixture.db, testutil.PostgresSweepWriter,
			func(writer *gorm.DB) {
				for name, update := range map[string]string{
					"accepted": `
						UPDATE evm_sweep_broadcast_attempts
						   SET status = 'accepted',
						       provider_reference = '` + prepared.TxHash + `',
						       safe_context =
						           '{"exact_persisted_bytes":true,"network_send_attempted":true,"phase":"accepted"}'::jsonb,
						       completed_at = clock_timestamp(),
						       updated_at = clock_timestamp()
						 WHERE id = '` + prepared.BroadcastAttemptID.String() + `'`,
					"ambiguous": `
						UPDATE evm_sweep_broadcast_attempts
						   SET status = 'ambiguous',
						       safe_error_code = 'forged_ambiguous',
						       safe_context =
						           '{"exact_persisted_bytes":true,"phase":"ambiguous","send_outcome":"unknown"}'::jsonb,
						       completed_at = clock_timestamp(),
						       updated_at = clock_timestamp()
						 WHERE id = '` + prepared.BroadcastAttemptID.String() + `'`,
					"split execution": `
						UPDATE evm_sweep_leg_executions
						   SET status = 'broadcast',
						       lease_owner = NULL, lease_acquired_at = NULL,
						       lease_expires_at = NULL,
						       updated_at = clock_timestamp()
						 WHERE id = '` + fixture.lease.ExecutionID.String() + `'`,
				} {
					if err := writer.Exec(update).Error; postgresCode(err) != "23514" {
						t.Fatalf("%s error = %v, want deferred 23514", name, err)
					}
				}
			},
		)

		var state struct {
			Execution  string `gorm:"column:execution_status"`
			Allocation string `gorm:"column:allocation_status"`
			Attempt    string `gorm:"column:attempt_status"`
		}
		if err := fixture.db.Raw(`
			SELECT execution.status AS execution_status,
			       allocation.status AS allocation_status,
			       attempt.status AS attempt_status
			  FROM evm_sweep_leg_executions AS execution
			  JOIN evm_sweep_nonce_allocations AS allocation
			    ON allocation.evm_sweep_leg_execution_id = execution.id
			  JOIN evm_sweep_broadcast_attempts AS attempt
			    ON attempt.evm_sweep_leg_execution_id = execution.id
			 WHERE execution.id = ?
		`, fixture.lease.ExecutionID).Scan(&state).Error; err != nil {
			t.Fatal(err)
		}
		if state.Execution != "signing" || state.Allocation != "signed" ||
			state.Attempt != "started" {
			t.Fatalf("forged transaction leaked state: %+v", state)
		}
	})

	t.Run("resolved without fenced claim", func(t *testing.T) {
		fixture := newPreparedNativeFixture(t)
		prepared := prepareMigration27Attempt(t, fixture)
		caseID := uuid.New()
		testutil.WithPostgresRole(
			t, fixture.db, testutil.PostgresSweepWriter,
			func(writer *gorm.DB) {
				if err := writer.Transaction(func(tx *gorm.DB) error {
					return transitionPreparedAttemptToReconciliation(
						tx, caseID, fixture.item.ProjectID, fixture, prepared,
					)
				}); err != nil {
					t.Fatalf("create reconciliation case: %v", err)
				}
				err := writer.Exec(`
					UPDATE evm_sweep_reconciliation_cases
					   SET status = 'resolved',
					       next_attempt_at = NULL,
					       resolution_code = 'observed_exact_transaction',
					       resolution_actor_id = 'forged-worker',
					       resolved_at = clock_timestamp(),
					       updated_at = clock_timestamp()
					 WHERE id = ?
				`, caseID).Error
				if postgresCode(err) != "23514" {
					t.Fatalf("unclaimed resolved error = %v, want 23514", err)
				}
			},
		)
	})

	for _, signature := range []string{
		"public.assert_evm_sweep_broadcast_state_consistency(uuid)",
		"public.check_evm_sweep_broadcast_state_consistency()",
	} {
		var allowed bool
		if err := testutil.NewPostgresDB(t).Raw(`
			SELECT has_function_privilege(?, ?::regprocedure, 'EXECUTE')
		`, testutil.PostgresSweepWriter, signature).Scan(&allowed).Error; err != nil {
			t.Fatalf("probe %s ACL: %v", signature, err)
		}
		if allowed {
			t.Fatalf("sweep writer can execute internal definer boundary %s", signature)
		}
	}
}

func TestEVMSweepBroadcastRecoveryMigration27OneAttemptPerReconciliationFence(
	t *testing.T,
) {
	fixture := newPreparedNativeFixture(t)
	prepared := prepareMigration27Attempt(t, fixture)
	caseID := uuid.New()

	testutil.WithPostgresRole(
		t, fixture.db, testutil.PostgresSweepWriter,
		func(writer *gorm.DB) {
			if err := writer.Transaction(func(tx *gorm.DB) error {
				return transitionPreparedAttemptToReconciliation(
					tx, caseID, fixture.item.ProjectID, fixture, prepared,
				)
			}); err != nil {
				t.Fatalf("create reconciliation case: %v", err)
			}

			claimedAt := time.Now().UTC().Truncate(time.Microsecond)
			if err := writer.Exec(`
				UPDATE evm_sweep_reconciliation_cases
				   SET status = 'running', attempt_count = 1,
				       next_attempt_at = NULL, last_attempt_at = ?,
				       lease_owner = 'reconciliation-worker',
				       lease_acquired_at = ?,
				       lease_expires_at = ?,
				       lease_fencing_token = 1, updated_at = ?
				 WHERE id = ?
			`, claimedAt, claimedAt, claimedAt.Add(time.Minute), claimedAt,
				caseID).Error; err != nil {
				t.Fatalf("claim reconciliation case: %v", err)
			}

			insert := func(id uuid.UUID, number int) error {
				return writer.Exec(`
					INSERT INTO evm_sweep_broadcast_attempts (
						id, signed_transaction_intent_id,
						evm_sweep_leg_execution_id, blockchain_id,
						attempt_number, attempt_token,
						execution_fencing_token, reconciliation_case_id,
						reconciliation_fencing_token, provider, worker_id,
						status, safe_context, started_at, created_at, updated_at
					) SELECT
						?, ?, ?, ?, ?, ?, ?, ?, 1,
						'reconciliation-rpc', 'reconciliation-worker',
						'started',
						'{"exact_persisted_bytes":true,"phase":"prepared_no_send"}'::jsonb,
						db_time.now, db_time.now, db_time.now
					  FROM (SELECT clock_timestamp() AS now) AS db_time
				`, id, prepared.SignedIntentID, fixture.lease.ExecutionID,
					fixture.asset.BlockchainID, number, uuid.New(),
					fixture.lease.FencingToken, caseID).Error
			}
			if err := insert(uuid.New(), 2); err != nil {
				t.Fatalf("insert first reconciliation attempt: %v", err)
			}
			// The same claim fence admits exactly one attempt number, so a
			// second attempt must collide on the unique index rather than be
			// waved through with a fresh number.
			if err := insert(uuid.New(), 2); postgresCode(err) != "23505" {
				t.Fatalf("second same-fence attempt error = %v, want 23505", err)
			}
		},
	)
}

func TestEVMSweepBroadcastRecoveryMigration27RealInitialLifecycle(t *testing.T) {
	for _, test := range []struct {
		name             string
		disableAuthority bool
		callbackError    error
		wantError        error
		wantAttempt      string
		wantParent       string
		wantCases        int64
	}{
		{
			name: "accepted", wantAttempt: "accepted",
			wantParent: "broadcast",
		},
		{
			name: "ambiguous callback", callbackError: errors.New("rpc timeout"),
			wantError:   evmsweep.ErrInitialBroadcastAmbiguous,
			wantAttempt: "ambiguous", wantParent: "reconciliation_required",
			wantCases: 1,
		},
		{
			name: "rejected before callback", disableAuthority: true,
			wantError:   evmsweep.ErrInitialBroadcastRejected,
			wantAttempt: "rejected", wantParent: "reconciliation_required",
			wantCases: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPreparedNativeFixture(t)
			prepared := prepareMigration27Attempt(t, fixture)
			if test.disableAuthority {
				disableSweepFixture(t, fixture.db, fixture.asset)
			}

			callbacks := 0
			callback := func(
				_ context.Context,
				wire []byte,
			) (string, error) {
				callbacks++
				if !bytes.Equal(wire, prepared.SignedTransactionBytes()) {
					t.Fatal("broadcast callback did not receive exact persisted bytes")
				}
				return prepared.TxHash, test.callbackError
			}
			err := fixture.store.BroadcastInitial(
				t.Context(), prepared, 30*time.Second, time.Second, callback,
			)
			if !errors.Is(err, test.wantError) {
				t.Fatalf("BroadcastInitial() error = %v, want %v", err, test.wantError)
			}
			wantCallbacks := 1
			if test.disableAuthority {
				wantCallbacks = 0
			}
			if callbacks != wantCallbacks {
				t.Fatalf("callbacks = %d, want %d", callbacks, wantCallbacks)
			}

			var state struct {
				Execution  string `gorm:"column:execution_status"`
				Allocation string `gorm:"column:allocation_status"`
				Attempt    string `gorm:"column:attempt_status"`
				Cases      int64  `gorm:"column:case_count"`
			}
			if err := fixture.db.Raw(`
				SELECT execution.status AS execution_status,
				       allocation.status AS allocation_status,
				       attempt.status AS attempt_status,
				       (
				           SELECT count(*)
				             FROM evm_sweep_reconciliation_cases
				            WHERE signed_transaction_intent_id = intent.id
				       ) AS case_count
				  FROM evm_sweep_leg_executions AS execution
				  JOIN evm_sweep_nonce_allocations AS allocation
				    ON allocation.evm_sweep_leg_execution_id = execution.id
				  JOIN evm_sweep_signed_transaction_intents AS intent
				    ON intent.evm_sweep_leg_execution_id = execution.id
				  JOIN evm_sweep_broadcast_attempts AS attempt
				    ON attempt.signed_transaction_intent_id = intent.id
				   AND attempt.reconciliation_case_id IS NULL
				 WHERE execution.id = ?
			`, prepared.ExecutionID).Scan(&state).Error; err != nil {
				t.Fatal(err)
			}
			if state.Execution != test.wantParent ||
				state.Allocation != test.wantParent ||
				state.Attempt != test.wantAttempt ||
				state.Cases != test.wantCases {
				t.Fatalf("durable lifecycle state = %+v", state)
			}

			err = fixture.store.BroadcastInitial(
				t.Context(), prepared, 30*time.Second, time.Second,
				func(context.Context, []byte) (string, error) {
					callbacks++
					return "", errors.New("replay callback must not run")
				},
			)
			if !errors.Is(err, test.wantError) {
				t.Fatalf("replay error = %v, want %v", err, test.wantError)
			}
			if callbacks != wantCallbacks {
				t.Fatalf("replay invoked callback: count=%d", callbacks)
			}
		})
	}
}

func prepareMigration27Attempt(
	t *testing.T,
	fixture preparedFixture,
) evmsweep.PreparedSweepAttempt {
	t.Helper()
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	)
	if err != nil {
		t.Fatalf("prepare signed attempt: %v", err)
	}
	return *prepared
}

func acceptMigration27Attempt(
	db *gorm.DB,
	fixture preparedFixture,
	prepared evmsweep.PreparedSweepAttempt,
) error {
	if err := db.Exec(`
		UPDATE evm_sweep_broadcast_attempts
		   SET status = 'accepted', provider_reference = ?,
		       safe_context =
		           '{"exact_persisted_bytes":true,"network_send_attempted":true,"phase":"accepted"}'::jsonb,
		       completed_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'started'
	`, prepared.TxHash, prepared.BroadcastAttemptID).Error; err != nil {
		return err
	}
	if err := db.Exec(`
		UPDATE evm_sweep_nonce_allocations
		   SET status = 'broadcast', broadcast_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ?
	`, prepared.NonceAllocationID).Error; err != nil {
		return err
	}
	return db.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'broadcast',
		       lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ?
	`, fixture.lease.ExecutionID).Error
}

func assertMigration27Schema(t *testing.T, db *gorm.DB) {
	t.Helper()
	for table, columns := range map[string][]string{
		"evm_sweep_broadcast_attempts": {
			"provider_reference", "safe_error_code", "completed_at", "updated_at",
		},
		"evm_sweep_reconciliation_cases": {
			"resolution_code", "resolution_actor_id", "resolved_at",
		},
	} {
		for _, column := range columns {
			if !migration27ColumnExists(t, db, table, column) {
				t.Fatalf("migration 27 column %s.%s is missing", table, column)
			}
		}
	}
	for _, constraint := range []string{
		"ck_evm_sweep_broadcast_attempts_status",
		"ck_evm_sweep_broadcast_attempts_result",
		"ck_evm_sweep_reconciliation_status",
		"ck_evm_sweep_reconciliation_queue",
		"ck_evm_sweep_reconciliation_error",
		"ck_evm_sweep_reconciliation_resolution",
	} {
		if !evmSweepConstraintExists(t, db, constraint) {
			t.Fatalf("migration 27 constraint %s is missing", constraint)
		}
	}
	for _, index := range []string{
		"uq_evm_sweep_broadcast_attempts_reconciliation_fence",
		"idx_evm_sweep_broadcast_attempts_started",
		"idx_evm_sweep_reconciliation_ready",
		"idx_evm_sweep_reconciliation_expired_lease",
		"idx_evm_sweep_reconciliation_attention",
	} {
		if !migration27IndexExists(t, db, index) {
			t.Fatalf("migration 27 index %s is missing", index)
		}
	}
	for _, routine := range []string{
		"public.assert_evm_sweep_broadcast_state_consistency(uuid)",
		"public.check_evm_sweep_broadcast_state_consistency()",
	} {
		if !migration26RoutineExists(t, db, routine) {
			t.Fatalf("migration 27 routine %s is missing", routine)
		}
	}
	for _, column := range []string{
		"status", "provider_reference", "safe_error_code", "safe_context",
		"completed_at", "updated_at",
	} {
		if !migration27RoleHasColumnPrivilege(
			t, db, testutil.PostgresSweepWriter,
			"evm_sweep_broadcast_attempts", column, "UPDATE",
		) {
			t.Fatalf("sweep writer lacks attempt UPDATE(%s)", column)
		}
	}
	assertMigration27DefinerClosed(
		t, db, "public.check_evm_sweep_broadcast_state_consistency()",
	)
}

func assertMigration27RemovedAndMigration26Restored(t *testing.T, db *gorm.DB) {
	t.Helper()
	for table, columns := range map[string][]string{
		"evm_sweep_broadcast_attempts": {
			"provider_reference", "safe_error_code", "completed_at", "updated_at",
		},
		"evm_sweep_reconciliation_cases": {
			"resolution_code", "resolution_actor_id", "resolved_at",
		},
	} {
		for _, column := range columns {
			if migration27ColumnExists(t, db, table, column) {
				t.Fatalf("migration 27 down retained %s.%s", table, column)
			}
		}
	}
	for _, routine := range []string{
		"public.assert_evm_sweep_broadcast_state_consistency(uuid)",
		"public.check_evm_sweep_broadcast_state_consistency()",
	} {
		if migration26RoutineExists(t, db, routine) {
			t.Fatalf("migration 27 down retained %s", routine)
		}
	}
	for _, index := range []string{
		"uq_evm_sweep_broadcast_attempts_reconciliation_fence",
		"idx_evm_sweep_reconciliation_ready",
		"idx_evm_sweep_reconciliation_expired_lease",
		"idx_evm_sweep_reconciliation_attention",
	} {
		if migration27IndexExists(t, db, index) {
			t.Fatalf("migration 27 down retained %s", index)
		}
	}
	if !strings.Contains(
		migration26FunctionDef(
			t, db, "public.protect_evm_sweep_broadcast_attempt()",
		),
		"broadcast-attempt evidence is immutable",
	) {
		t.Fatal("migration 27 down did not restore immutable m26 attempts")
	}
	if !strings.Contains(
		migration26FunctionDef(
			t, db, "public.validate_new_evm_sweep_reconciliation_case()",
		),
		"current_attempt_status <> 'started'",
	) {
		t.Fatal("migration 27 down did not restore m26 reconciliation admission")
	}
	if !strings.Contains(
		migration26FunctionDef(t, db, "public.protect_evm_sweep_leg_execution()"),
		"expired EVM sweep signing owner cannot advance execution",
	) {
		t.Fatal("migration 27 down did not restore m26 execution expiry guard")
	}
	if migration27RoleHasColumnPrivilege(
		t, db, testutil.PostgresSweepWriter,
		"evm_sweep_broadcast_attempts", "status", "UPDATE",
	) {
		t.Fatal("migration 27 down retained attempt UPDATE authority")
	}
	assertMigration26Schema(t, db)
}

func migration27ColumnExists(
	t *testing.T,
	db *gorm.DB,
	table string,
	column string,
) bool {
	t.Helper()
	var exists bool
	if err := db.Raw(`
		SELECT EXISTS (
			SELECT 1
			  FROM information_schema.columns
			 WHERE table_schema = 'public'
			   AND table_name = ? AND column_name = ?
		)
	`, table, column).Scan(&exists).Error; err != nil {
		t.Fatalf("probe column %s.%s: %v", table, column, err)
	}
	return exists
}

func migration27IndexExists(t *testing.T, db *gorm.DB, index string) bool {
	t.Helper()
	var exists bool
	if err := db.Raw("SELECT to_regclass(?) IS NOT NULL", "public."+index).
		Scan(&exists).Error; err != nil {
		t.Fatalf("probe index %s: %v", index, err)
	}
	return exists
}

func migration27RoleHasColumnPrivilege(
	t *testing.T,
	db *gorm.DB,
	role string,
	table string,
	column string,
	privilege string,
) bool {
	t.Helper()
	var allowed bool
	if err := db.Raw(`
		SELECT has_column_privilege(?, ?::regclass, ?, ?)
	`, role, "public."+table, column, privilege).Scan(&allowed).Error; err != nil {
		t.Fatalf("probe %s %s(%s) on %s: %v",
			role, privilege, column, table, err)
	}
	return allowed
}

func assertMigration27DefinerClosed(
	t *testing.T,
	db *gorm.DB,
	signature string,
) {
	t.Helper()
	var boundary struct {
		SecurityDefiner bool `gorm:"column:security_definer"`
		FixedSearchPath bool `gorm:"column:fixed_search_path"`
		PublicExecute   bool `gorm:"column:public_execute"`
	}
	if err := db.Raw(`
		SELECT routine.prosecdef AS security_definer,
		       COALESCE(
		           'search_path=pg_catalog, public' = ANY (routine.proconfig),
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
		 WHERE routine.oid = ?::regprocedure
	`, signature).Scan(&boundary).Error; err != nil {
		t.Fatalf("inspect definer %s: %v", signature, err)
	}
	if !boundary.SecurityDefiner || !boundary.FixedSearchPath ||
		boundary.PublicExecute {
		t.Fatalf("unsafe migration 27 definer %s: %+v", signature, boundary)
	}
}
