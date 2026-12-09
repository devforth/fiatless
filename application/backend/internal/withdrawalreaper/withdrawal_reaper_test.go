package withdrawalreaper_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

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
