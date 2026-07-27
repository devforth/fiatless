package repositories_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestEVMSweepBroadcastRecoveryMigration27RoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	assertMigration27Schema(t, db)

	testutil.ApplyDownMigrationsFrom(t, db, 27)
	assertMigration27RemovedAndMigration26Restored(t, db)

	testutil.ApplyUpMigrationsFrom(t, db, 27)
	assertMigration27Schema(t, db)
}

func TestEVMSweepBroadcastRecoveryMigration27RestoresExactMigration26Catalog(
	t *testing.T,
) {
	db := testutil.NewPostgresDB(t)
	testutil.ApplyDownMigrationsFrom(t, db, 26)
	if err := db.Exec(migration27SQLFile(
		t, "26_evm_sweep_signed_preparation.up.sql",
	)).Error; err != nil {
		t.Fatalf("apply isolated migration 26: %v", err)
	}
	before := migration26BroadcastCatalogSnapshot(t, db)

	if err := db.Exec(migration27SQLFile(
		t, "27_evm_sweep_broadcast_recovery.up.sql",
	)).Error; err != nil {
		t.Fatalf("apply isolated migration 27: %v", err)
	}
	if err := db.Exec(migration27SQLFile(
		t, "27_evm_sweep_broadcast_recovery.down.sql",
	)).Error; err != nil {
		t.Fatalf("downgrade isolated migration 27: %v", err)
	}
	after := migration26BroadcastCatalogSnapshot(t, db)
	if after != before {
		t.Fatalf(
			"migration 27 down did not restore the exact migration 26 catalog\nbefore: %s\nafter:  %s",
			before, after,
		)
	}
}

func TestEVMSweepBroadcastRecoveryMigration27KeepsPreparedEvidence(t *testing.T) {
	fixture := newPreparedNativeFixture(t)
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0),
	)
	if err != nil {
		t.Fatalf("prepare signed attempt: %v", err)
	}
	disableSweepFixture(t, fixture.db, fixture.asset)

	testutil.ApplyDownMigrationsFrom(t, fixture.db, 27)

	var row struct {
		Status      string `gorm:"column:status"`
		SafeContext string `gorm:"column:safe_context"`
	}
	if err := fixture.db.Raw(`
		SELECT status, safe_context::text AS safe_context
		  FROM evm_sweep_broadcast_attempts
		 WHERE id = ?
	`, prepared.BroadcastAttemptID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Status != "started" ||
		!strings.Contains(row.SafeContext, `"phase": "prepared_no_send"`) {
		t.Fatalf("migration 26 prepared evidence changed: %+v", row)
	}
	assertMigration27RemovedAndMigration26Restored(t, fixture.db)

	testutil.ApplyUpMigrationsFrom(t, fixture.db, 27)
	assertMigration27Schema(t, fixture.db)
}

func TestEVMSweepBroadcastRecoveryMigration27DownRefusesEvidence(t *testing.T) {
	t.Run("terminal attempt", func(t *testing.T) {
		fixture := newPreparedNativeFixture(t)
		prepared := prepareMigration27Attempt(t, fixture)
		testutil.WithPostgresRole(
			t, fixture.db, testutil.PostgresSweepWriter,
			func(writer *gorm.DB) {
				if err := writer.Transaction(func(tx *gorm.DB) error {
					return acceptMigration27Attempt(tx, fixture, prepared)
				}); err != nil {
					t.Fatalf("accept exact attempt: %v", err)
				}
			},
		)
		disableSweepFixture(t, fixture.db, fixture.asset)

		err := fixture.db.Exec(
			testutil.ConcatenatedDownMigrationsFrom(t, 27),
		).Error
		if postgresCode(err) != "55000" ||
			!strings.Contains(err.Error(), "terminal or reconciliation attempt evidence") {
			t.Fatalf("terminal attempt downgrade error = %v", err)
		}
		if !migration27ColumnExists(
			t, fixture.db, "evm_sweep_broadcast_attempts", "completed_at",
		) {
			t.Fatal("refused downgrade removed terminal attempt columns")
		}
	})

	t.Run("reconciliation case", func(t *testing.T) {
		fixture := newPreparedNativeFixture(t)
		prepared := prepareMigration27Attempt(t, fixture)
		testutil.WithPostgresRole(
			t, fixture.db, testutil.PostgresSweepWriter,
			func(writer *gorm.DB) {
				if err := writer.Transaction(func(tx *gorm.DB) error {
					return transitionPreparedAttemptToReconciliation(
						tx, uuid.New(), fixture.item.ProjectID, fixture, prepared,
					)
				}); err != nil {
					t.Fatalf("create reconciliation evidence: %v", err)
				}
			},
		)
		disableSweepFixture(t, fixture.db, fixture.asset)

		err := fixture.db.Exec(
			testutil.ConcatenatedDownMigrationsFrom(t, 27),
		).Error
		if postgresCode(err) != "55000" ||
			!strings.Contains(err.Error(), "reconciliation evidence exists") {
			t.Fatalf("reconciliation downgrade error = %v", err)
		}
		if !migration27ColumnExists(
			t, fixture.db, "evm_sweep_reconciliation_cases", "resolved_at",
		) {
			t.Fatal("refused downgrade removed reconciliation columns")
		}
	})
}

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

func migration27SQLFile(t *testing.T, name string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve migration 27 test path")
	}
	raw, err := os.ReadFile(filepath.Join(
		filepath.Dir(file), "..", "..", "migrations", name,
	))
	if err != nil {
		t.Fatalf("read migration %s: %v", name, err)
	}
	return string(raw)
}

func migration26BroadcastCatalogSnapshot(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var snapshot string
	if err := db.Raw(`
		WITH target_relations AS (
		    SELECT relation.oid, relation.relname, relation.relacl
		      FROM pg_class AS relation
		     WHERE relation.oid IN (
		         'public.evm_sweep_leg_executions'::regclass,
		         'public.evm_sweep_broadcast_attempts'::regclass,
		         'public.evm_sweep_reconciliation_cases'::regclass
		     )
		), target_functions(signature) AS (
		    VALUES
		        ('public.protect_evm_sweep_leg_execution()'),
		        ('public.validate_new_evm_sweep_broadcast_attempt()'),
		        ('public.protect_evm_sweep_broadcast_attempt()'),
		        ('public.validate_new_evm_sweep_reconciliation_case()'),
		        ('public.protect_evm_sweep_reconciliation_case()')
		)
		SELECT jsonb_build_object(
		    'columns', (
		        SELECT jsonb_agg(
		            jsonb_build_object(
		                'relation', relation.relname,
		                'name', attribute.attname,
		                'type', pg_catalog.format_type(
		                    attribute.atttypid, attribute.atttypmod
		                ),
		                'not_null', attribute.attnotnull,
		                'default', pg_get_expr(
		                    default_value.adbin, default_value.adrelid
		                ),
		                'acl', COALESCE(attribute.attacl::text, '')
		            )
		            ORDER BY relation.relname, attribute.attnum
		        )
		          FROM target_relations AS relation
		          JOIN pg_attribute AS attribute
		            ON attribute.attrelid = relation.oid
		           AND attribute.attnum > 0 AND NOT attribute.attisdropped
		          LEFT JOIN pg_attrdef AS default_value
		            ON default_value.adrelid = attribute.attrelid
		           AND default_value.adnum = attribute.attnum
		    ),
		    'constraints', (
		        SELECT jsonb_object_agg(
		            constraint_row.conname,
		            pg_get_constraintdef(constraint_row.oid, true)
		        )
		          FROM pg_constraint AS constraint_row
		         WHERE constraint_row.conrelid IN (
		             SELECT oid FROM target_relations
		         )
		    ),
		    'indexes', (
		        SELECT jsonb_object_agg(
		            index_relation.relname,
		            pg_get_indexdef(index_row.indexrelid)
		        )
		          FROM pg_index AS index_row
		          JOIN pg_class AS index_relation
		            ON index_relation.oid = index_row.indexrelid
		         WHERE index_row.indrelid IN (
		             SELECT oid FROM target_relations
		         )
		    ),
		    'triggers', (
		        SELECT jsonb_object_agg(
		            relation.relname || '.' || trigger_row.tgname,
		            pg_get_triggerdef(trigger_row.oid, true)
		        )
		          FROM pg_trigger AS trigger_row
		          JOIN target_relations AS relation
		            ON relation.oid = trigger_row.tgrelid
		         WHERE NOT trigger_row.tgisinternal
		    ),
		    'functions', (
		        SELECT jsonb_object_agg(
		            signature,
		            pg_get_functiondef(to_regprocedure(signature))
		        )
		          FROM target_functions
		    ),
		    'relation_acl', (
		        SELECT jsonb_object_agg(
		            relname, COALESCE(relacl::text, '')
		        )
		          FROM target_relations
		    )
		)::text
	`).Scan(&snapshot).Error; err != nil {
		t.Fatalf("snapshot migration 26 broadcast catalog: %v", err)
	}
	return snapshot
}
