package repositories_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
	"fiatless/internal/withdrawalreaper"
)

// seedExhaustibleWithdrawal creates a queued withdrawal whose attempts are
// already spent. Every outbound Claim requires attempt_count < max_attempts, so
// this row is invisible to its own lane from the moment it is written.
func seedExhaustibleWithdrawal(
	t *testing.T, db *gorm.DB, fixture outboundAssetFixture, attempts, maxAttempts int,
) uuid.UUID {
	t.Helper()
	withdrawalID := uuid.New()
	if err := db.Exec(`
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, attempt_count, max_attempts, next_attempt_at,
			requested_by, created_at, updated_at
		) VALUES (
			?, ?, ?, ?, 1, 'treasury', 1, '1', 'address', 'destination-address',
			'normal', 'queued', ?, ?, clock_timestamp() - interval '1 minute',
			'reaper-test', now(), now()
		)
	`, withdrawalID, outboundDefaultProjectID, fixture.BlockchainID,
		fixture.NativeAssetID, attempts, maxAttempts).Error; err != nil {
		t.Fatalf("seed withdrawal: %v", err)
	}
	return withdrawalID
}

func withdrawalStatus(t *testing.T, db *gorm.DB, id uuid.UUID) string {
	t.Helper()
	var status string
	if err := db.Raw(`SELECT status FROM withdrawals WHERE id = ?`, id).
		Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	return status
}

// TestAnUnsignableWithdrawalIsFailedOnceItsAttemptsAreSpent.
//
// It could not pay anyone — no transaction was ever signed — and it could not
// be retried, because Claim requires attempt_count < max_attempts. Before this
// lane it stayed `queued` forever: a customer's withdrawal that nothing in the
// system was working on and nothing reported.
func TestAnUnsignableWithdrawalIsFailedOnceItsAttemptsAreSpent(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	spent := seedExhaustibleWithdrawal(t, db, fixture, 10, 10)
	live := seedExhaustibleWithdrawal(t, db, fixture, 3, 10)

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
		   AND failure_code = ? AND failure_retryable = false
		   AND next_attempt_at IS NULL AND completed_at IS NOT NULL
	`, spent, withdrawalreaper.FailureCode).Scan(&closed).Error; err != nil {
		t.Fatal(err)
	}
	if closed != 1 {
		t.Fatal("the exhausted withdrawal was not closed with its reason")
	}
	if got := withdrawalStatus(t, db, live); got != "queued" {
		t.Fatalf("a withdrawal with attempts left is %s, want queued", got)
	}

	// Running again finds nothing: the lane is idempotent, not a loop that
	// keeps rewriting terminal rows.
	if reaped, err := store.FailExhausted(
		context.Background(), []uuid.UUID{fixture.BlockchainID}, 50); err != nil || reaped != 0 {
		t.Fatalf("second pass reaped %d (err %v), want 0", reaped, err)
	}
}

// TestASignedWithdrawalIsNeverReaped is the safety half, and the reason this
// lane is narrow. A signed Bitcoin transaction never expires: it can confirm at
// any time, and settlement only claims broadcast and confirming. Closing such a
// row would orphan a payment that is still on its way, so the chains' own
// recovery lanes — which can actually prove unincludability — own that case.
func TestASignedWithdrawalIsNeverReaped(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	signed := seedExhaustibleWithdrawal(t, db, fixture, 9, 10)

	// An intent may only be written by a worker holding a live signing lease
	// (migration 8), so the fixture walks the real states rather than inserting
	// past the fence.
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
			id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, serializer, signer_key_reference,
			signer_key_version, signed_by, signed_at, created_at
		) VALUES (
			?, ?, ?, ?, ?, 1, 1, 'bitcoin', '{}'::jsonb, ?, '\x00'::bytea,
			sha256('\x00'::bytea), 'bitcoin-psbt', 'reaper-test-key', 'v1',
			'reaper-test', now(), now()
		)
	`, uuid.New(), signed, outboundDefaultProjectID, fixture.BlockchainID,
		fixture.NativeAssetID, "0x"+strings.Repeat("ab", 32)).Error; err != nil {
		t.Fatalf("seed a signed intent: %v", err)
	}
	// Back to queued with its attempts spent: the state a rejected send leaves
	// behind, with the signed bytes still able to confirm.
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
	if got := withdrawalStatus(t, db, signed); got != "queued" {
		t.Fatalf("the signed withdrawal is %s, want it left alone", got)
	}
}
