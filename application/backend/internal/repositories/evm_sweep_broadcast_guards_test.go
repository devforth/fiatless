package repositories_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestEVMSweepBroadcastRejectsWriterSplitStates(
	t *testing.T,
) {
	t.Parallel()
	t.Run("terminal and split parent states", func(t *testing.T) {
		fixture := newPreparedNativeFixture(t)
		prepared := prepareSignedSweepAttempt(t, fixture)

		testutil.WithPostgresRole(
			t, fixture.db, testutil.PostgresRuntimeRole,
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
		prepared := prepareSignedSweepAttempt(t, fixture)
		caseID := uuid.New()
		testutil.WithPostgresRole(
			t, fixture.db, testutil.PostgresRuntimeRole,
			func(writer *gorm.DB) {
				if err := writer.Transaction(func(tx *gorm.DB) error {
					return transitionPreparedAttemptToReconciliation(
						tx, caseID, fixture, prepared,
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
		`, testutil.PostgresRuntimeRole, signature).Scan(&allowed).Error; err != nil {
			t.Fatalf("probe %s ACL: %v", signature, err)
		}
		if allowed {
			t.Fatalf("sweep writer can execute internal definer boundary %s", signature)
		}
	}
}

func TestEVMSweepBroadcastOneAttemptPerReconciliationFence(
	t *testing.T,
) {
	t.Parallel()
	fixture := newPreparedNativeFixture(t)
	prepared := prepareSignedSweepAttempt(t, fixture)
	caseID := uuid.New()

	testutil.WithPostgresRole(
		t, fixture.db, testutil.PostgresRuntimeRole,
		func(writer *gorm.DB) {
			if err := writer.Transaction(func(tx *gorm.DB) error {
				return transitionPreparedAttemptToReconciliation(
					tx, caseID, fixture, prepared,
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
			if err := insert(uuid.New(), 2); postgresCode(err) != "23505" {
				t.Fatalf("second same-fence attempt error = %v, want 23505", err)
			}
		},
	)
}

// A person's removal or a network turned off leaves a signed leg to finish; an asset leaving the allowlist does not.
func TestEVMSweepBroadcastRealInitialLifecycle(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		withdraw      func(*testing.T, *gorm.DB, outboundAssetFixture)
		callbackError error
		wantError     error
		wantAttempt   string
		wantParent    string
		wantCases     int64
	}{
		{
			name: "accepted", wantAttempt: "accepted",
			wantParent: "broadcast",
		},
		{
			name: "accepted after the sweep capability was withdrawn", withdraw: disableSweepFixture,
			wantAttempt: "accepted", wantParent: "broadcast",
		},
		{
			name: "ambiguous callback", callbackError: errors.New("rpc timeout"),
			wantError:   evmsweep.ErrInitialBroadcastAmbiguous,
			wantAttempt: "ambiguous", wantParent: "reconciliation_required",
			wantCases: 1,
		},
		{
			name: "rejected before callback", withdraw: quarantineSweepFixture,
			wantError:   evmsweep.ErrInitialBroadcastRejected,
			wantAttempt: "rejected", wantParent: "reconciliation_required",
			wantCases: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPreparedNativeFixture(t)
			prepared := prepareSignedSweepAttempt(t, fixture)
			if test.withdraw != nil {
				test.withdraw(t, fixture.db, fixture.asset)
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
			if errors.Is(test.wantError, evmsweep.ErrInitialBroadcastRejected) {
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

func prepareSignedSweepAttempt(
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

// The swept native leaves the allowlist: the executor's authority, unlike a person's removal, ends its in-flight legs.
func quarantineSweepFixture(t *testing.T, db *gorm.DB, fixture outboundAssetFixture) {
	t.Helper()
	result := db.Exec(`
		UPDATE chain_asset_states
		   SET state = 'quarantined', reason_code = 'operator_quarantine', deposit_enabled = false,
		       withdraw_enabled = false, sweep_enabled = false, updated_at = clock_timestamp()
		 WHERE chain_asset_id = ?`, fixture.NativeAssetID)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("quarantine the swept native: rows=%d err=%v", result.RowsAffected, result.Error)
	}
}
