package repositories_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
	"fiatless/internal/withdrawalreaper"
)

// Withdrawal lifecycle events are written by the transition itself.
//
// The merchant contract promises an event for queued, broadcast, confirmed,
// failed, reorged and attempts-exhausted on every chain. Before migration 98
// that promise was one Go call per chain per state, and only EVM and Solana had
// written any of them: Tron, Bitcoin and XRPL settled in silence, and every
// attempts-exhausted transition closed a customer's withdrawal without a word.
//
// These tests drive `withdrawals` the way a lane drives it — the reaper's real
// statement, and the status transitions the outbound stores issue — and assert
// the event exists, carries the money exactly once, and shares the transition's
// fate.

type lifecycleEvent struct {
	EventType string `gorm:"column:event_type"`
	Payload   []byte `gorm:"column:payload"`
	ProjectID string `gorm:"column:project_id"`
}

func lifecycleEvents(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) []lifecycleEvent {
	t.Helper()
	var rows []lifecycleEvent
	if err := db.Raw(`
		SELECT event_type, payload::text AS payload, project_id::text AS project_id
		  FROM outbox_events
		 WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?
		 ORDER BY created_at, event_type
	`, withdrawalID.String()).Scan(&rows).Error; err != nil {
		t.Fatalf("load withdrawal lifecycle events: %v", err)
	}
	return rows
}

func lifecycleEventTypes(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) []string {
	t.Helper()
	rows := lifecycleEvents(t, db, withdrawalID)
	types := make([]string, 0, len(rows))
	for _, row := range rows {
		types = append(types, row.EventType)
	}
	return types
}

func requireLifecycleEvent(
	t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, eventType string,
) map[string]any {
	t.Helper()
	var found []lifecycleEvent
	for _, row := range lifecycleEvents(t, db, withdrawalID) {
		if row.EventType == eventType {
			found = append(found, row)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s events = %d, want exactly 1 (all: %v)",
			eventType, len(found), lifecycleEventTypes(t, db, withdrawalID))
	}
	var payload map[string]any
	if err := json.Unmarshal(found[0].Payload, &payload); err != nil {
		t.Fatalf("decode %s payload: %v", eventType, err)
	}
	return payload
}

// requireMoney asserts the payload names what moved, once, in the shape the
// deposit-side transaction.confirmed event already uses.
func requireMoney(t *testing.T, payload map[string]any, assetID uuid.UUID, amount string) {
	t.Helper()
	raw, ok := payload["amounts"].([]any)
	if !ok || len(raw) != 1 {
		t.Fatalf("payload amounts = %v, want exactly one entry", payload["amounts"])
	}
	entry, ok := raw[0].(map[string]any)
	if !ok {
		t.Fatalf("payload amount entry = %v, want an object", raw[0])
	}
	if entry["chain_asset_id"] != assetID.String() || entry["amount"] != amount {
		t.Fatalf("payload amount entry = %v, want asset %s amount %s",
			entry, assetID, amount)
	}
	// The money is stated once. A second spelling of the same fact is a second
	// contract, and integrators eventually disagree about which one is real.
	if _, duplicated := payload["amount"]; duplicated {
		t.Fatal("payload states the amount twice")
	}
	if _, duplicated := payload["asset_id"]; duplicated {
		t.Fatal("payload states the asset twice")
	}
}

// TestEveryWithdrawalTransitionWritesItsEvent walks the states an outbound lane
// walks, with the statements those lanes issue, and asserts each one announced
// itself. Nothing here is chain-specific: the trigger is on `withdrawals`, so
// the lane that issued the UPDATE — EVM, Tron, Bitcoin, Solana, XRPL, a
// recovery path or an operator's psql session — cannot opt out of it.
func TestEveryWithdrawalTransitionWritesItsEvent(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	withdrawalID := seedExhaustibleWithdrawal(t, db, fixture, 0, 10)

	queued := requireLifecycleEvent(t, db, withdrawalID, "withdrawal.queued")
	if queued["status"] != "queued" || queued["network_id"] != fixture.BlockchainID.String() {
		t.Fatalf("queued payload = %v", queued)
	}
	requireMoney(t, queued, fixture.NativeAssetID, "1")

	for _, step := range []struct {
		status string
		update string
	}{
		{"signing", `
			UPDATE withdrawals
			   SET status = 'signing', lease_owner = 'lifecycle-test',
			       lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + interval '30 minutes',
			       lease_fencing_token = lease_fencing_token + 1,
			       attempt_count = attempt_count + 1,
			       last_attempt_at = clock_timestamp(),
			       next_attempt_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ?`},
		{"broadcast", `
			UPDATE withdrawals
			   SET status = 'broadcast', tx_hash = '0xab11',
			       lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL,
			       broadcast_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ?`},
	} {
		if err := db.Exec(step.update, withdrawalID).Error; err != nil {
			t.Fatalf("transition to %s: %v", step.status, err)
		}
		payload := requireLifecycleEvent(t, db, withdrawalID, "withdrawal."+step.status)
		if payload["status"] != step.status {
			t.Fatalf("%s payload status = %v", step.status, payload["status"])
		}
	}

	broadcast := requireLifecycleEvent(t, db, withdrawalID, "withdrawal.broadcast")
	requireMoney(t, broadcast, fixture.NativeAssetID, "1")
	if broadcast["tx_hash"] != "0xab11" {
		t.Fatalf("broadcast payload tx_hash = %v, want 0xab11", broadcast["tx_hash"])
	}

	// `confirming` and `confirmed` need a settled chain transaction to satisfy
	// ck_withdrawals_confirmation_link, so they are proved where they actually
	// happen: the EVM, Tron and XRPL settlement tests.
	want := []string{
		"withdrawal.queued", "withdrawal.signing", "withdrawal.broadcast",
	}
	got := lifecycleEventTypes(t, db, withdrawalID)
	if len(got) != len(want) {
		t.Fatalf("lifecycle events = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("lifecycle events = %v, want %v", got, want)
		}
	}
}

// TestAWithdrawalEventCannotOutliveARolledBackTransition is the half that makes
// this an outbox rather than a notification. An event written after the commit
// can be lost; one written before can describe a transition that never
// happened. Both directions are asserted here.
func TestAWithdrawalEventCannotOutliveARolledBackTransition(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	withdrawalID := seedExhaustibleWithdrawal(t, db, fixture, 0, 10)

	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'failed', failure_code = 'rolled_back',
			       failure_message = 'rolled back', failure_retryable = false,
			       next_attempt_at = NULL,
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ?`, withdrawalID).Error; err != nil {
			return err
		}
		return errAbandonLifecycleTransition
	})
	// Checking identity (not just err != nil) matters here specifically: the
	// UPDATE runs first inside the callback, so a real failure in that statement
	// would also make err non-nil and this test would pass while never having
	// exercised the deliberate-rollback path it claims to.
	if !errors.Is(err, errAbandonLifecycleTransition) {
		t.Fatalf("transaction error = %v, want errAbandonLifecycleTransition", err)
	}

	if got := withdrawalStatus(t, db, withdrawalID); got != "queued" {
		t.Fatalf("withdrawal status = %s, want the rolled-back queued", got)
	}
	for _, event := range lifecycleEventTypes(t, db, withdrawalID) {
		if event == "withdrawal.failed" {
			t.Fatal("a rolled-back transition left a withdrawal.failed event behind")
		}
	}

	// The committed transition does carry its event, in the same transaction.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE withdrawals
			   SET status = 'failed', failure_code = 'committed',
			       failure_message = 'committed', failure_retryable = false,
			       next_attempt_at = NULL,
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ?`, withdrawalID).Error
	}); err != nil {
		t.Fatalf("commit the failing transition: %v", err)
	}
	failed := requireLifecycleEvent(t, db, withdrawalID, "withdrawal.failed")
	if failed["failure_code"] != "committed" {
		t.Fatalf("failed payload = %v, want failure_code committed", failed)
	}
	requireMoney(t, failed, fixture.NativeAssetID, "1")
}

var errAbandonLifecycleTransition = &lifecycleRollback{}

type lifecycleRollback struct{}

func (*lifecycleRollback) Error() string { return "abandon the lifecycle transition" }

// TestExhaustedAttemptsAnnounceThemselves drives the real reaper — the lane
// that closes a withdrawal nothing will ever retry — and asserts the merchant
// is told. This transition used to be entirely silent: the customer's money was
// never sent and the only record was a status column nobody subscribes to.
func TestExhaustedAttemptsAnnounceThemselves(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	withdrawalID := seedExhaustibleWithdrawal(t, db, fixture, 10, 10)

	store, err := withdrawalreaper.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if reaped, err := store.FailExhausted(
		context.Background(), []uuid.UUID{fixture.BlockchainID}, 50); err != nil || reaped != 1 {
		t.Fatalf("reaped %d (err %v), want 1", reaped, err)
	}

	payload := requireLifecycleEvent(t, db, withdrawalID, "withdrawal.attempts_exhausted")
	if payload["failure_code"] != withdrawalreaper.FailureCode || payload["status"] != "failed" {
		t.Fatalf("attempts-exhausted payload = %v", payload)
	}
	requireMoney(t, payload, fixture.NativeAssetID, "1")

	// Exhaustion is its own terminal outcome, not also an ordinary failure: a
	// merchant must not be told twice that one withdrawal ended.
	for _, event := range lifecycleEventTypes(t, db, withdrawalID) {
		if event == "withdrawal.failed" {
			t.Fatal("attempts exhaustion emitted a second terminal event")
		}
	}
}

// TestARepeatedStatusEmitsOneEvent pins determinism. Outbound lanes bounce a
// withdrawal between queued and signing on every retry, and a rebroadcast
// re-enters broadcast; an integrator must see one event per state reached, not
// one per attempt.
func TestARepeatedStatusEmitsOneEvent(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	withdrawalID := seedExhaustibleWithdrawal(t, db, fixture, 0, 10)

	for attempt := 0; attempt < 3; attempt++ {
		if err := db.Exec(`
			UPDATE withdrawals
			   SET status = 'signing', lease_owner = 'lifecycle-test',
			       lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + interval '30 minutes',
			       lease_fencing_token = lease_fencing_token + 1,
			       attempt_count = attempt_count + 1,
			       last_attempt_at = clock_timestamp(),
			       next_attempt_at = NULL, updated_at = clock_timestamp()
			 WHERE id = ?`, withdrawalID).Error; err != nil {
			t.Fatalf("take the signing lease: %v", err)
		}
		if err := db.Exec(`
			UPDATE withdrawals
			   SET status = 'queued', lease_owner = NULL, lease_acquired_at = NULL,
			       lease_expires_at = NULL,
			       next_attempt_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ?`, withdrawalID).Error; err != nil {
			t.Fatalf("return to the queue: %v", err)
		}
	}

	got := lifecycleEventTypes(t, db, withdrawalID)
	if len(got) != 2 {
		t.Fatalf("lifecycle events = %v, want one queued and one signing", got)
	}
}

// TestTheRuntimeRoleCanWriteLifecycleEvents proves the boundary the workers
// actually run behind. Migration 24 revokes EXECUTE on every later routine and
// grants table privileges one migration at a time, so a trigger that works for
// the schema owner can still fail for `fiatless_runtime` — which is the only
// role that ever transitions a withdrawal.
func TestTheRuntimeRoleCanWriteLifecycleEvents(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	withdrawalID := seedExhaustibleWithdrawal(t, db, fixture, 0, 10)

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Exec(`
			UPDATE withdrawals
			   SET status = 'failed', failure_code = 'runtime_role_test',
			       failure_message = 'runtime role test', failure_retryable = false,
			       next_attempt_at = NULL,
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ?`, withdrawalID).Error; err != nil {
			t.Fatalf("the runtime role could not transition a withdrawal: %v", err)
		}
	})

	requireLifecycleEvent(t, db, withdrawalID, "withdrawal.failed")
}
