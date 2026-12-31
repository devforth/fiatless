package withdrawalreaper_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"
)

func TestAnUnsignableWithdrawalIsFailedOnceItsAttemptsAreSpent(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	spent := testutil.SeedExhaustibleWithdrawal(t, db, fixture, 10, 10)
	live := testutil.SeedExhaustibleWithdrawal(t, db, fixture, 3, 10)

	store, err := withdrawalreaper.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	reaped, err := store.FailExhausted(
		context.Background(), []uuid.UUID{fixture.BlockchainID}, 50)
	if err != nil {
		t.Fatalf("fail exhausted withdrawals: %v", err)
	}
	if reaped != 1 {
		t.Fatalf("reaped %d withdrawals, want exactly the exhausted one", reaped)
	}

	var closed int64
	if err := db.Raw(`
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'failed'
		   AND failure_code = ?
		   AND next_attempt_at IS NULL AND completed_at IS NOT NULL
	`, spent, withdrawalreaper.FailureCode).Scan(&closed).Error; err != nil {
		t.Fatal(err)
	}
	if closed != 1 {
		t.Fatal("the exhausted withdrawal was not closed with its reason")
	}
	if got := testutil.WithdrawalStatus(t, db, live); got != "queued" {
		t.Fatalf("a withdrawal with attempts left is %s, want queued", got)
	}

	if reaped, err := store.FailExhausted(
		context.Background(), []uuid.UUID{fixture.BlockchainID}, 50); err != nil || reaped != 0 {
		t.Fatalf("second pass reaped %d (err %v), want 0", reaped, err)
	}
}

// The schema refuses to fail a payout that holds a nonce, a state only a fault leaves: it is passed by, and the ones
// beside it end.
func TestAPayoutTheSchemaWouldRefuseToFailStopsNoOther(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	holds := testutil.SeedExhaustibleWithdrawal(t, db, fixture, 10, 10)
	beside := testutil.SeedExhaustibleWithdrawal(t, db, fixture, 10, 10)
	const address = "0x00000000000000000000000000000000000000aa"
	state := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO evm_account_nonce_states (id, blockchain_id, address, next_nonce)
		VALUES (?, ?, ?, 8)`, state, fixture.BlockchainID, address)
	testutil.WithTriggersDisabled(t, db, "evm_nonce_allocations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO evm_nonce_allocations (id, nonce_state_id, blockchain_id, address, withdrawal_id, nonce,
			       allocation_fencing_token, withdrawal_fencing_token, allocated_by)
			VALUES (gen_random_uuid(), ?, ?, ?, ?, 7, 1, 1, 'lane')`, state, fixture.BlockchainID, address, holds)
	})
	store, err := withdrawalreaper.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	reaped, err := store.FailExhausted(t.Context(), []uuid.UUID{fixture.BlockchainID}, 50)
	if err != nil || reaped != 1 {
		t.Fatalf("reaped %d (%v), want the one beside it", reaped, err)
	}
	if held, other := testutil.WithdrawalStatus(t, db, holds), testutil.WithdrawalStatus(t, db, beside); held != "queued" ||
		other != "failed" {
		t.Fatalf("the payout with a nonce is %s and the one beside it %s, want queued and failed", held, other)
	}
}

// A signed tx can still confirm, so reaping it would orphan a payment on its way.
func TestASignedWithdrawalIsNeverReaped(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	signed := testutil.SeedExhaustibleWithdrawal(t, db, fixture, 9, 10)

	if err := db.Exec(`
		UPDATE withdrawals
		   SET status = 'signing', lease_owner = 'reaper-test',
		       lease_acquired_at = clock_timestamp(),
		       lease_expires_at = clock_timestamp() + interval '30 minutes',
		       lease_fencing_token = lease_fencing_token + 1,
		       attempt_count = attempt_count + 1,
		       last_attempt_at = clock_timestamp(),
		       next_attempt_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ?`, signed).Error; err != nil {
		t.Fatalf("take the signing lease: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, signer_key_reference,
			signed_by, signed_at, created_at
		) VALUES (
			?, ?, ?, ?, 1, 1, 'bitcoin', '{}'::jsonb, ?, '\x00'::bytea,
			sha256('\x00'::bytea), 'reaper-test-key',
			'reaper-test', now(), now()
		)
	`, uuid.New(), signed, fixture.BlockchainID,
		fixture.NativeAssetID, strings.Repeat("ab", 32)).Error; err != nil {
		t.Fatalf("seed a signed intent: %v", err)
	}
	// Queued and exhausted, as a rejected send leaves it: only the signed intent keeps it from the reaper.
	if err := db.Exec(`
		UPDATE withdrawals
		   SET status = 'queued', lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL,
		       next_attempt_at = clock_timestamp() - interval '1 minute',
		       updated_at = clock_timestamp()
		 WHERE id = ?`, signed).Error; err != nil {
		t.Fatalf("return the withdrawal to the queue: %v", err)
	}

	store, err := withdrawalreaper.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	reaped, err := store.FailExhausted(
		context.Background(), []uuid.UUID{fixture.BlockchainID}, 50)
	if err != nil {
		t.Fatalf("fail exhausted withdrawals: %v", err)
	}
	if reaped != 0 {
		t.Fatal("a withdrawal with a signed transaction was closed; a payment still in flight would be orphaned")
	}
	if got := testutil.WithdrawalStatus(t, db, signed); got != "queued" {
		t.Fatalf("the signed withdrawal is %s, want it left alone", got)
	}
}

// An ended payout has nothing left to reconcile, so its open cases go, on a network this process does not run too, each
// with an audit row and its set-aside mark. A running case and an open payout's stay, and a case a lane holds is passed
// by, not waited for.
func TestTheOpenCasesOfEndedPayoutsAreCancelled(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	const open, running = "attempt_count = attempt_count", `status = 'running', next_attempt_at = NULL, attempt_count = 1,
		last_attempt_at = now(), lease_owner = 'lane', lease_acquired_at = now(),
		lease_expires_at = now() + interval '1 hour', lease_fencing_token = 1`
	const attention = `status = 'operator_attention', next_attempt_at = NULL, attention_reason_code = 'looked_at',
		attention_requested_at = now()`
	seed := func(payout, state string) uuid.UUID {
		t.Helper()
		id, intent, open := testutil.SeedExhaustibleWithdrawal(t, db, fixture, 1, 10), uuid.New(), uuid.New()
		testutil.WithTriggersDisabled(t, db, "signed_transaction_intents", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `
				INSERT INTO signed_transaction_intents (id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation,
				       withdrawal_fencing_token, protocol, protocol_identity, tx_hash, signed_transaction_bytes,
				       signed_transaction_sha256, signer_key_reference, signed_by, signed_at)
				VALUES (?, ?, ?, ?, 1, 1, 'bitcoin', '{}', encode(sha256(?::text::bytea), 'hex'), ?::text::bytea,
				        sha256(?::text::bytea), 'key', 'reaper-test', now())`, intent, id, fixture.BlockchainID,
				fixture.NativeAssetID, id, id, id)
		})
		testutil.WithTriggersDisabled(t, db, "outbound_reconciliation_cases", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `INSERT INTO outbound_reconciliation_cases (id, blockchain_id, withdrawal_id,
				signed_transaction_intent_id, reason_code, created_by) VALUES (?, ?, ?, ?, 'unanswered', 'reaper-test')`,
				open, fixture.BlockchainID, id, intent)
			testutil.MustExec(t, tx, `UPDATE outbound_reconciliation_cases SET `+state+` WHERE id = ?`, open)
		})
		if payout == "failed" {
			testutil.PastThePayoutEndingRules(t, db, func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator',
					failure_message = 'ended', completed_at = now(), next_attempt_at = NULL WHERE id = ?`, id)
			})
		}
		if err := quarantine.SetAside(db, quarantine.Item{Lane: quarantine.Reconciliation, ID: open,
			BlockchainID: fixture.BlockchainID}, "refused"); err != nil {
			t.Fatal(err)
		}
		return open
	}
	stand := func(id uuid.UUID) string {
		t.Helper()
		var state string
		if err := db.Raw(`
			SELECT parked.status || '/' || COALESCE(parked.resolution_code, '-') || '/' ||
			       COALESCE((SELECT audit.actor_type || ':' || (audit.before_state ->> 'status') FROM audit_events AS audit
			                  WHERE audit.id = parked.resolution_audit_event_id
			                    AND audit.target_id = parked.id::text), '-') || '/' ||
			       (SELECT count(*) FROM lane_item_quarantine WHERE item_id = parked.id)
			  FROM outbound_reconciliation_cases AS parked WHERE parked.id = ?`, id).Row().Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	pending, asked := seed("failed", open), seed("failed", attention)
	taken, working, live := seed("failed", attention), seed("failed", running), seed("queued", attention)

	lane := db.Begin()
	defer lane.Rollback()
	testutil.MustExec(t, lane, `SELECT 1 FROM outbound_reconciliation_cases WHERE id = ? FOR UPDATE`, taken)
	pass := func() {
		t.Helper()
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			store, err := withdrawalreaper.NewStore(runtime)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if err := store.Task(withdrawalreaper.Config{NetworkIDs: []uuid.UUID{uuid.New()}}).Do(ctx); err != nil {
				t.Fatalf("the reaper's pass: %v", err)
			}
		})
	}
	pass()
	for name, want := range map[uuid.UUID]string{
		pending: "cancelled/payout_ended/system:pending/0",
		asked:   "cancelled/payout_ended/system:operator_attention/0",
		taken:   "operator_attention/-/-/1",
		working: "running/-/-/1",
		live:    "operator_attention/-/-/1",
	} {
		if got := stand(name); got != want {
			t.Errorf("a case is %s, want %s", got, want)
		}
	}
	if err := lane.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	pass()
	if got := stand(taken); got != "cancelled/payout_ended/system:operator_attention/0" {
		t.Fatalf("the case its lane let go is %s, want it cancelled", got)
	}
}
