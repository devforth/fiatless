package evmsweep

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/models"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// A sent leg whose no-send proof holds, on each family the expiry exit serves, and the stream the proof reads.
type provenExpiry struct {
	*consolidationCore
	stream string
	lane   []tasks.Task
}

var provenExpiries = []struct {
	name  string
	build func(t *testing.T) provenExpiry
}{
	{"tron", func(t *testing.T) provenExpiry {
		f := newTronSweepFixture(t)
		f.sendAmbiguously(t)
		f.advanceTronChain(t, "1 millisecond")
		return provenExpiry{f.core(), TronProfile.CheckpointStream, f.laneTasks()}
	}},
	{"solana", func(t *testing.T) provenExpiry {
		f := newSolanaSweepFixture(t, models.AssetStandardNative, true)
		f.sendAmbiguously(t)
		f.advanceChain(t, uint64(f.scalar(t, `
			SELECT last_valid_block_height FROM solana_sweep_transaction_intents WHERE blockchain_id = ?`,
			f.blockchainID))+1+solanaruntime.MaxReorgDepthCeiling)
		return provenExpiry{f.core(), SolanaProfile.CheckpointStream, f.laneTasks()}
	}},
	{"xrpl", func(t *testing.T) provenExpiry {
		f := newXRPLSweepFixture(t)
		f.sendAmbiguously(t)
		f.advanceChain(t, f.scalar(t, `
			SELECT last_ledger_sequence FROM xrpl_sweep_transaction_intents WHERE blockchain_id = ?`,
			f.blockchainID)+int64(xrplruntime.MaxReorgDepth))
		return provenExpiry{f.core(), XRPLProfile.CheckpointStream, f.laneTasks()}
	}},
}

// The scanner commits a failed tick after the exit chose its leg and before the leg guard re-reads the checkpoint.
func TestAScannerTickBetweenTheExpiryChoiceAndItsGuardParksNothing(t *testing.T) {
	t.Parallel()
	for _, family := range provenExpiries {
		t.Run(family.name, func(t *testing.T) {
			p := family.build(t)
			testutil.MustExec(t, p.db, `
				CREATE FUNCTION public.test_wait_for_the_scanner() RETURNS trigger
				LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
				BEGIN
					PERFORM 1 FROM chain_sync_checkpoints WHERE blockchain_id = NEW.blockchain_id FOR UPDATE;
					RETURN NEW;
				END $$`)
			// Sorts before the leg guard: triggers fire in name order.
			testutil.MustExec(t, p.db, `
				CREATE TRIGGER a_test_wait_for_the_scanner BEFORE UPDATE ON evm_sweep_leg_executions
				FOR EACH ROW WHEN (NEW.status = 'expired_unsent') EXECUTE FUNCTION public.test_wait_for_the_scanner()`)
			tick := p.db.Begin()
			testutil.MustExec(t, tick, `
				UPDATE chain_sync_checkpoints SET scanner_stale = true, last_error = 'read_head_failed',
				       updated_at = clock_timestamp()
				 WHERE blockchain_id = ? AND stream = ?`, p.blockchainID, p.stream)
			var xid string
			if err := tick.Raw(`SELECT txid_current()::text`).Scan(&xid).Error; err != nil {
				t.Fatal(err)
			}
			committed := make(chan error, 1)
			go func() { committed <- commitOnceWaitedOn(p.db, tick, xid) }()

			err := runExpiryAsRuntime(t, p)
			if waitErr := <-committed; waitErr != nil {
				t.Fatal(waitErr)
			}
			if !errors.Is(err, ErrCheckpointUnavailable) {
				t.Fatalf("the exit over a scanner tick that failed under it = %v, want back-pressure (%v)",
					err, ErrCheckpointUnavailable)
			}
			requireLeg(t, p.consolidationCore, "reconciliation_required", "active")

			testutil.MustExec(t, p.db, `DROP TRIGGER a_test_wait_for_the_scanner ON evm_sweep_leg_executions`)
			testutil.SetCheckpoint(t, p.db, p.blockchainID, p.stream, testutil.HealthyCheckpoint)
			runLaneTask(t, p.lane, "expiry")
			requireExpiredUnsent(t, p)
		})
	}
}

// The guard refusing a proof a fresh read still admits is a mirror mismatch: the leg parks as expiry_proof_refused,
// and the exit takes it once the guard agrees.
func TestALegParkedOnARefusedExpiryProofExpiresOnceTheGuardAgrees(t *testing.T) {
	t.Parallel()
	for _, family := range provenExpiries {
		t.Run(family.name, func(t *testing.T) {
			p := family.build(t)
			stop := failTheScannerInsideTheExit(t, p.db)
			if err := runExpiryAsRuntime(t, p); !errors.Is(err, ErrExecutionConflict) {
				t.Fatalf("the exit refused on a proof a fresh read admits = %v, want %v", err, ErrExecutionConflict)
			}
			requireParkedOnTheProof(t, p)
			requireSweepRefusal(t, p.db.Exec(`
				UPDATE evm_sweep_leg_executions SET attention_reason_code = 'closed_by_operator',
				       updated_at = clock_timestamp()
				 WHERE blockchain_id = ?`, p.blockchainID).Error,
				"55000", "terminal EVM sweep leg executions are immutable")

			// Parked already: refused again, it stays parked and the lane says why.
			if err := runExpiryAsRuntime(t, p); err == nil || err.Error() != ErrExecutionConflict.Error() {
				t.Fatalf("the exit refused again on a parked leg = %v, want %v", err, ErrExecutionConflict)
			}
			requireParkedOnTheProof(t, p)
			stop()

			// While the proof does not hold, neither the exit nor a direct write takes it.
			testutil.SetCheckpoint(t, p.db, p.blockchainID, p.stream, `last_error = 'read_head_failed'`)
			runLaneTask(t, p.lane, "expiry")
			requireParkedOnTheProof(t, p)
			requireSweepRefusal(t, expireParkedLeg(p), "55000", expiryPassedConstraint)

			testutil.SetCheckpoint(t, p.db, p.blockchainID, p.stream, testutil.HealthyCheckpoint)
			if err := runExpiryAsRuntime(t, p); err != nil {
				t.Fatalf("the exit once the guard agrees: %v", err)
			}
			requireExpiredUnsent(t, p)
		})
	}
}

// Only the code the exit parks with leaves by the exit: a leg parked for any other reason stays with its operator.
func TestALegParkedForAnotherReasonDoesNotExpire(t *testing.T) {
	t.Parallel()
	p := provenExpiries[0].build(t)
	testutil.MustExec(t, p.db, `
		UPDATE evm_sweep_leg_executions
		   SET status = 'operator_attention', attention_reason_code = 'closed_by_operator',
		       attention_requested_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE blockchain_id = ?`, p.blockchainID)
	runLaneTask(t, p.lane, "expiry")
	requireLeg(t, p.consolidationCore, "operator_attention", "active")
	requireSweepRefusal(t, expireParkedLeg(p), "55000", "terminal EVM sweep leg executions are immutable")
}

// Any other refusal parks under its own code, and the exit takes the leg once the database admits it.
func TestALegTheDatabaseRefusesForAnotherReasonParksUnderItsOwnCode(t *testing.T) {
	t.Parallel()
	for _, family := range provenExpiries {
		t.Run(family.name, func(t *testing.T) {
			p := family.build(t)
			testutil.MustExec(t, p.db, `
				CREATE FUNCTION public.test_refuse_the_release() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
					RAISE EXCEPTION 'a release this test refuses' USING ERRCODE = '23514';
				END $$`)
			testutil.MustExec(t, p.db, `
				CREATE TRIGGER a_test_refuse_the_release BEFORE UPDATE ON evm_sweep_fee_reservations
				FOR EACH ROW WHEN (NEW.status = 'released') EXECUTE FUNCTION public.test_refuse_the_release()`)
			if err := runExpiryAsRuntime(t, p); !errors.Is(err, ErrExecutionConflict) {
				t.Fatalf("the exit refused for another reason = %v, want %v", err, ErrExecutionConflict)
			}
			requireParkedAs(t, p, "expiry_exit_refused")
			if err := runExpiryAsRuntime(t, p); !errors.Is(err, ErrExecutionConflict) {
				t.Fatalf("the exit refused again on the parked leg = %v, want %v", err, ErrExecutionConflict)
			}
			requireParkedAs(t, p, "expiry_exit_refused")

			testutil.MustExec(t, p.db, `DROP TRIGGER a_test_refuse_the_release ON evm_sweep_fee_reservations`)
			if err := runExpiryAsRuntime(t, p); err != nil {
				t.Fatalf("the exit once the database admits the leg: %v", err)
			}
			requireExpiredUnsent(t, p)
		})
	}
}

// Bytes landing between the exit's choice and its guard park nothing; the adoption lane takes the leg.
func TestALandingBetweenTheExpiryChoiceAndItsGuardParksNothing(t *testing.T) {
	t.Parallel()
	for _, family := range provenExpiries {
		t.Run(family.name, func(t *testing.T) {
			p := family.build(t)
			hash := p.text(t, `SELECT tx_hash FROM evm_sweep_signed_transaction_intents WHERE blockchain_id = ?`,
				p.blockchainID)
			testutil.MustExec(t, p.db, `
				CREATE FUNCTION public.test_wait_for_the_scanner() RETURNS trigger
				LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
				BEGIN
					PERFORM 1 FROM chain_sync_checkpoints WHERE blockchain_id = NEW.blockchain_id FOR UPDATE;
					RETURN NEW;
				END $$`)
			testutil.MustExec(t, p.db, `
				CREATE TRIGGER a_test_wait_for_the_scanner BEFORE UPDATE ON evm_sweep_leg_executions
				FOR EACH ROW WHEN (NEW.status = 'expired_unsent') EXECUTE FUNCTION public.test_wait_for_the_scanner()`)
			// A healthy scanner step that stores the leg's transaction.
			tick := p.db.Begin()
			testutil.MustExec(t, tick, `UPDATE chain_sync_checkpoints SET updated_at = clock_timestamp()
				WHERE blockchain_id = ? AND stream = ?`, p.blockchainID, p.stream)
			testutil.MustExec(t, tick, `
				INSERT INTO chain_transactions (
					id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
					succeeded, sender_address, effective_policy_id, effective_policy_version, confirmation_mode,
					required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
					progress_percent, confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
				) SELECT gen_random_uuid(), ?, ?, block.id, block.position, block.block_hash, 'confirmed', TRUE, ?, ?, 1,
				         'count', 1, 1, 0, 100, now(), now(), false, now(), now()
				    FROM chain_blocks AS block WHERE block.id = ?`,
				p.blockchainID, hash, p.seed.depositAddress, p.policyID, p.blockID)
			var xid string
			if err := tick.Raw(`SELECT txid_current()::text`).Scan(&xid).Error; err != nil {
				t.Fatal(err)
			}
			committed := make(chan error, 1)
			go func() { committed <- commitOnceWaitedOn(p.db, tick, xid) }()

			err := runExpiryAsRuntime(t, p)
			if waitErr := <-committed; waitErr != nil {
				t.Fatal(waitErr)
			}
			if !errors.Is(err, ErrCheckpointUnavailable) {
				t.Fatalf("the exit over a landing under it = %v, want back-pressure (%v)", err, ErrCheckpointUnavailable)
			}
			requireLeg(t, p.consolidationCore, "reconciliation_required", "active")

			testutil.MustExec(t, p.db, `DROP TRIGGER a_test_wait_for_the_scanner ON evm_sweep_leg_executions`)
			runLaneTask(t, p.lane, "reconciliation")
			requireLeg(t, p.consolidationCore, "broadcast", "active")
		})
	}
}

// The exit closes the leg's case in any open status; the case guard closes a case that way only beside an expired leg.
func TestAnExpiringLegClosesItsOpenCase(t *testing.T) {
	t.Parallel()
	for _, open := range []struct {
		name, set, sqlState, refusal string
		parked                       bool
	}{
		{"pending", "", "23514", "invalid EVM sweep reconciliation status transition pending -> resolved", false},
		{"retry", `status = 'retry', next_attempt_at = clock_timestamp()`,
			"23514", "invalid EVM sweep reconciliation status transition retry -> resolved", false},
		{"operator_attention", `status = 'operator_attention', next_attempt_at = NULL,
			attention_reason_code = 'reconciliation_attempts_exhausted', attention_requested_at = clock_timestamp()`,
			"55000", "an escalated EVM sweep reconciliation may only adopt its exact landed transaction", false},
		// The barrier reads no case beside a parked leg, so only the guard keeps this one open.
		{"pending beside a parked leg", "", "23514",
			"invalid EVM sweep reconciliation status transition pending -> resolved", true},
	} {
		t.Run(open.name, func(t *testing.T) {
			p := provenExpiries[0].build(t)
			if open.set != "" {
				// Only an EVM lane claims a case; the status is placed as one would leave it.
				testutil.WithTriggersDisabled(t, p.db, "evm_sweep_reconciliation_cases", func(tx *gorm.DB) {
					testutil.MustExec(t, tx, `UPDATE evm_sweep_reconciliation_cases SET `+open.set+`,
						updated_at = clock_timestamp() WHERE blockchain_id = ?`, p.blockchainID)
				})
			}
			if open.parked {
				testutil.MustExec(t, p.db, `
					UPDATE evm_sweep_leg_executions
					   SET status = 'operator_attention', attention_reason_code = 'expiry_proof_refused',
					       attention_requested_at = clock_timestamp(), updated_at = clock_timestamp()
					 WHERE blockchain_id = ?`, p.blockchainID)
			}
			requireSweepRefusal(t, p.db.Exec(`
				UPDATE evm_sweep_reconciliation_cases
				   SET status = 'resolved', resolution_code = 'expired_unsent', resolution_actor_id = 'test',
				       resolved_at = clock_timestamp(), next_attempt_at = NULL, updated_at = clock_timestamp()
				 WHERE blockchain_id = ?`, p.blockchainID).Error, open.sqlState, open.refusal)
			if err := runExpiryAsRuntime(t, p); err != nil {
				t.Fatalf("the exit beside a %s case: %v", open.name, err)
			}
			requireExpiredUnsent(t, p)
		})
	}
}

// Beside an expired leg its case still resolves only with its evidence kept.
func TestAnExpiredLegsCaseResolvesOnlyWithItsEvidenceKept(t *testing.T) {
	t.Parallel()
	p := provenExpiries[0].build(t)
	leg := p.anyExecution(t)
	resolve := func(rewrite string) error {
		tx := p.db.Begin()
		defer tx.Rollback()
		expireAsTheExitDid(t, tx, leg)
		if err := tx.Exec(`
			UPDATE evm_sweep_reconciliation_cases
			   SET status = 'resolved', resolution_code = 'expired_unsent', resolution_actor_id = 'test',
			       resolved_at = clock_timestamp(), next_attempt_at = NULL, updated_at = clock_timestamp()`+rewrite+`
			 WHERE evm_sweep_leg_execution_id = ?`, leg).Error; err != nil {
			return err
		}
		return tx.Commit().Error
	}
	for _, rewrite := range []string{
		`, attention_reason_code = 'reconciliation_attempts_exhausted'`,
		`, attention_requested_at = clock_timestamp()`,
		`, lease_fencing_token = lease_fencing_token + 1`,
		`, attempt_count = attempt_count + 1`,
		`, last_attempt_at = clock_timestamp()`,
		`, last_safe_error_code = 'reconciliation_lookup_failed'`,
		`, last_error_at = clock_timestamp()`,
		`, safe_context = safe_context || '{"rewritten": true}'`,
	} {
		requireSweepRefusal(t, resolve(rewrite), "23514",
			"invalid EVM sweep reconciliation status transition pending -> resolved")
	}
	if err := resolve(""); err != nil {
		t.Fatalf("the case beside its expired leg, evidence kept: %v", err)
	}
}

// A scanner hiccup parked the leg, and its address used to stay unswept for good.
func TestATronAddressParkedByAScannerHiccupIsSweptAgain(t *testing.T) {
	t.Parallel()
	f := newTronSweepFixture(t)
	f.sendAmbiguously(t)
	f.advanceTronChain(t, "1 millisecond")
	parkedLeg := f.tronExecution(t)
	stop := failTheScannerInsideTheExit(t, f.db)
	if err := expiryTask(t, f.laneTasks()).Do(t.Context()); !errors.Is(err, ErrExecutionConflict) {
		t.Fatalf("the hiccup = %v, want the leg parked (%v)", err, ErrExecutionConflict)
	}
	stop()
	requireLeg(t, f.core(), "operator_attention", "active")

	// The scanner's next steps, and every lane task, several times.
	f.buryTronChain(t, 3)
	for round := 0; round < 5; round++ {
		for _, task := range f.laneTasks() {
			if err := task.Do(t.Context()); err != nil {
				t.Logf("round %d task %s: %v", round, task.Name, err)
			}
		}
	}
	if state := readReleasedState(t, f.core(), parkedLeg); state != (releasedState{
		Execution: "expired_unsent", Item: "skipped", Hold: "released", Reason: "expired_without_inclusion",
	}) {
		t.Fatalf("the parked leg after five rounds on a healthy scanner: %+v", state)
	}
	if f.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND id <> ?`,
		f.blockchainID, parkedLeg) == 0 {
		t.Fatal("the address was not swept again once its parked leg ended")
	}
}

// failTheScannerInsideTheExit fails a scanner tick inside the exit's own transaction, ahead of the leg guard; the
// exit's rollback takes the failure back with it, so a fresh read still chooses the leg.
func failTheScannerInsideTheExit(t *testing.T, db *gorm.DB) (stop func()) {
	t.Helper()
	testutil.MustExec(t, db, `
		CREATE FUNCTION public.test_fail_the_scanner() RETURNS trigger
		LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
		BEGIN
			UPDATE chain_sync_checkpoints SET scanner_stale = true, last_error = 'read_head_failed',
			       updated_at = clock_timestamp()
			 WHERE blockchain_id = NEW.blockchain_id;
			RETURN NEW;
		END $$`)
	testutil.MustExec(t, db, `
		CREATE TRIGGER a_test_fail_the_scanner BEFORE UPDATE ON evm_sweep_leg_executions
		FOR EACH ROW WHEN (NEW.status = 'expired_unsent') EXECUTE FUNCTION public.test_fail_the_scanner()`)
	return func() { testutil.MustExec(t, db, `DROP TRIGGER a_test_fail_the_scanner ON evm_sweep_leg_executions`) }
}

func expiryTask(t *testing.T, lane []tasks.Task) tasks.Task {
	t.Helper()
	for _, task := range lane {
		if strings.HasSuffix(task.Name, "-sweep-expiry") {
			return task
		}
	}
	t.Fatal("the lane schedules no expiry task")
	return tasks.Task{}
}

func runExpiryAsRuntime(t *testing.T, p provenExpiry) (err error) {
	t.Helper()
	expiry := expiryTask(t, p.lane)
	testutil.WithPostgresRole(t, p.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		schemaOwner := p.executions.db
		p.executions.db = runtime
		defer func() { p.executions.db = schemaOwner }()
		err = expiry.Do(context.Background())
	})
	return err
}

// commitOnceWaitedOn commits tick once another session waits on it; a tick nobody waited on proves nothing.
func commitOnceWaitedOn(db, tick *gorm.DB, xid string) error {
	waited := false
	for deadline := time.Now().Add(20 * time.Second); !waited && time.Now().Before(deadline); {
		var waiters int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_locks
			 WHERE locktype = 'transactionid' AND transactionid::text = ? AND NOT granted`, xid).
			Scan(&waiters).Error; err != nil {
			tick.Rollback()
			return err
		}
		waited = waiters > 0
		time.Sleep(5 * time.Millisecond)
	}
	if err := tick.Commit().Error; err != nil {
		return err
	}
	if !waited {
		return errors.New("the exit never waited on the scanner's tick, so the tick landed nowhere near its guard")
	}
	return nil
}

func expireParkedLeg(p provenExpiry) error {
	return p.db.Exec(`
		UPDATE evm_sweep_leg_executions
		   SET status = 'expired_unsent', attention_reason_code = NULL, attention_requested_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ?`, p.blockchainID).Error
}

func requireParkedOnTheProof(t *testing.T, p provenExpiry) {
	t.Helper()
	requireParkedAs(t, p, "expiry_proof_refused")
}

func requireParkedAs(t *testing.T, p provenExpiry, want string) {
	t.Helper()
	requireLeg(t, p.consolidationCore, "operator_attention", "active")
	if reason := p.text(t, `
		SELECT attention_reason_code FROM evm_sweep_leg_executions WHERE blockchain_id = ?`,
		p.blockchainID); reason != want {
		t.Fatalf("the leg is parked as %q, want %s", reason, want)
	}
}

func requireExpiredUnsent(t *testing.T, p provenExpiry) {
	t.Helper()
	requireLeg(t, p.consolidationCore, "expired_unsent", "released")
	if got := p.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations AS reservation
		  JOIN evm_sweep_items AS item ON item.id = reservation.evm_sweep_item_id
		 WHERE reservation.blockchain_id = ?
		   AND reservation.release_reason_code = 'expired_without_inclusion'
		   AND item.status = 'skipped' AND item.skip_reason_code = 'expired_unsent'`,
		p.blockchainID); got != 1 {
		t.Fatal("the hold was not released for the expiration with its item skipped")
	}
	// Its case closes with it, or SweepReconciliationNotResolving would count it for good.
	if got := p.text(t, `
		SELECT string_agg(status || '/' || COALESCE(resolution_code, ''), ',')
		  FROM evm_sweep_reconciliation_cases WHERE blockchain_id = ?`, p.blockchainID); got != "resolved/expired_unsent" {
		t.Fatalf("the expired leg's case is %q, want resolved/expired_unsent", got)
	}
}
