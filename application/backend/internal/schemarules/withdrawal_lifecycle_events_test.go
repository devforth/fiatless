package schemarules

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"
)

type lifecycleEvent struct {
	EventType string `gorm:"column:event_type"`
	Payload   []byte `gorm:"column:payload"`
}

func lifecycleEvents(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) []lifecycleEvent {
	t.Helper()
	var rows []lifecycleEvent
	if err := db.Raw(`
		SELECT event_type, payload::text AS payload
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

// The payout's asset and amount as getPayout names them, with the asset's and the network's codes beside the ids.
func requireMoney(t *testing.T, db *gorm.DB, payload map[string]any, assetID uuid.UUID, amount string) {
	t.Helper()
	var codes struct {
		Network string `gorm:"column:network"`
		Asset   string `gorm:"column:asset"`
	}
	if err := db.Raw(`
		SELECT chain.code AS network, coin.code AS asset
		  FROM chain_assets AS asset
		  JOIN coins AS coin ON coin.id = asset.coin_id
		  JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id
		  JOIN chains AS chain ON chain.id = blockchain.chain_id
		 WHERE asset.id = ?`, assetID).Scan(&codes).Error; err != nil {
		t.Fatal(err)
	}
	if payload["asset_id"] != assetID.String() || payload["amount"] != amount || codes.Asset == "" ||
		payload["asset"] != codes.Asset || payload["network"] != codes.Network {
		t.Fatalf("payload = %v, want asset %s (%s on %s) amount %s", payload, assetID, codes.Asset, codes.Network, amount)
	}
	if _, nested := payload["amounts"]; nested {
		t.Fatal("payload states the amount as a list")
	}
}

func TestEveryWithdrawalTransitionWritesItsEvent(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	withdrawalID := testutil.SeedExhaustibleWithdrawal(t, db, fixture, 0, 10)

	queued := requireLifecycleEvent(t, db, withdrawalID, "payout.queued")
	if queued["status"] != "queued" || queued["network_id"] != fixture.BlockchainID.String() ||
		queued["payout_id"] != withdrawalID.String() {
		t.Fatalf("queued payload = %v", queued)
	}
	requireMoney(t, db, queued, fixture.NativeAssetID, "1")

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
	}

	broadcast := requireLifecycleEvent(t, db, withdrawalID, "payout.broadcast")
	requireMoney(t, db, broadcast, fixture.NativeAssetID, "1")
	if broadcast["tx_hash"] != "0xab11" {
		t.Fatalf("broadcast payload tx_hash = %v, want 0xab11", broadcast["tx_hash"])
	}

	// No event announces signing; confirming/confirmed need a settled transaction, so the settlement tests cover them.
	want := []string{"payout.queued", "payout.broadcast"}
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

func TestAWithdrawalEventCannotOutliveARolledBackTransition(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	withdrawalID := testutil.SeedExhaustibleWithdrawal(t, db, fixture, 0, 10)

	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE withdrawals
			   SET status = 'failed', failure_code = 'rolled_back',
			       failure_message = 'rolled back',
			       next_attempt_at = NULL,
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ?`, withdrawalID).Error; err != nil {
			return err
		}
		return errAbandonLifecycleTransition
	})
	// Match the sentinel: a failing UPDATE would also return an error and skip the rollback path.
	if !errors.Is(err, errAbandonLifecycleTransition) {
		t.Fatalf("transaction error = %v, want errAbandonLifecycleTransition", err)
	}

	if got := testutil.WithdrawalStatus(t, db, withdrawalID); got != "queued" {
		t.Fatalf("withdrawal status = %s, want the rolled-back queued", got)
	}
	for _, event := range lifecycleEventTypes(t, db, withdrawalID) {
		if event == "payout.failed" {
			t.Fatal("a rolled-back transition left a payout.failed event behind")
		}
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE withdrawals
			   SET status = 'failed', failure_code = 'committed',
			       failure_message = 'committed',
			       next_attempt_at = NULL,
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ?`, withdrawalID).Error
	}); err != nil {
		t.Fatalf("commit the failing transition: %v", err)
	}
	failed := requireLifecycleEvent(t, db, withdrawalID, "payout.failed")
	if failure, _ := failed["failure"].(map[string]any); failure["code"] != "committed" ||
		failure["message"] != "committed" || len(failure) != 2 {
		t.Fatalf("failed payload = %v, want failure {code, message} committed", failed)
	}
	requireMoney(t, db, failed, fixture.NativeAssetID, "1")
}

var errAbandonLifecycleTransition = &lifecycleRollback{}

type lifecycleRollback struct{}

func (*lifecycleRollback) Error() string { return "abandon the lifecycle transition" }

// Spent attempts are a failure like any other: one payout.failed, its code attempts_exhausted.
func TestExhaustedAttemptsAnnounceAPayoutFailure(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	withdrawalID := testutil.SeedExhaustibleWithdrawal(t, db, fixture, 10, 10)

	store, err := withdrawalreaper.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if reaped, err := store.FailExhausted(
		context.Background(), []uuid.UUID{fixture.BlockchainID}, 50); err != nil || reaped != 1 {
		t.Fatalf("reaped %d (err %v), want 1", reaped, err)
	}

	payload := requireLifecycleEvent(t, db, withdrawalID, "payout.failed")
	if failure, _ := payload["failure"].(map[string]any); failure["code"] != withdrawalreaper.FailureCode ||
		payload["status"] != "failed" {
		t.Fatalf("attempts-exhausted payload = %v", payload)
	}
	requireMoney(t, db, payload, fixture.NativeAssetID, "1")
	if got := lifecycleEventTypes(t, db, withdrawalID); len(got) != 2 {
		t.Fatalf("lifecycle events = %v, want payout.queued and one payout.failed", got)
	}
}

func TestARepeatedStatusEmitsOneEvent(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	withdrawalID := testutil.SeedExhaustibleWithdrawal(t, db, fixture, 0, 10)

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

	// Signing is never announced, and queued only the first time.
	if got := lifecycleEventTypes(t, db, withdrawalID); len(got) != 1 || got[0] != "payout.queued" {
		t.Fatalf("lifecycle events = %v, want one payout.queued", got)
	}
}

// Tests run as the schema owner; a trigger that works for it can still fail for the runtime role.
func TestTheRuntimeRoleCanWriteLifecycleEvents(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	withdrawalID := testutil.SeedExhaustibleWithdrawal(t, db, fixture, 0, 10)

	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Exec(`
			UPDATE withdrawals
			   SET status = 'failed', failure_code = 'runtime_role_test',
			       failure_message = 'runtime role test',
			       next_attempt_at = NULL,
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ?`, withdrawalID).Error; err != nil {
			t.Fatalf("the runtime role could not transition a withdrawal: %v", err)
		}
	})

	requireLifecycleEvent(t, db, withdrawalID, "payout.failed")
}
