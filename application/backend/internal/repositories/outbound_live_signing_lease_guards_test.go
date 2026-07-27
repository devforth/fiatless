package repositories_test

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestOutboundLiveSigningLeaseGuardsMigrationRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	assertOutboundLiveLeaseGuards(t, db, true)

	testutil.ApplyDownMigrationsFrom(t, db, 12)
	assertOutboundLiveLeaseGuards(t, db, false)

	testutil.ApplyUpMigrationsFrom(t, db, 12)
	assertOutboundLiveLeaseGuards(t, db, true)
}

func TestOutboundPreparationWritesRequireLiveSigningLease(t *testing.T) {
	t.Run("withdrawal reservation", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := seedOutboundAssetFixture(t, db)
		account := createOutboundAccount(t, db, fixture, fixture.TokenAssetID)
		creditOutboundAccount(t, db, account, ledger.MustParseExactAmount("10"))
		const owner = "reservation-lease-worker"

		liveWithdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
		liveFence := claimOutboundWithdrawalWithTTL(t, db, liveWithdrawal.ID, owner, 5*time.Minute)
		liveReservation := newOutboundReservation(
			account, liveWithdrawal, models.WithdrawalReservationPurposePrincipal,
			"1", liveFence, owner,
		)
		if err := db.Omit(clause.Associations).Create(&liveReservation).Error; err != nil {
			t.Fatalf("create reservation with live signing lease: %v", err)
		}

		expiredWithdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
		expiredFence := claimOutboundWithdrawalWithTTL(t, db, expiredWithdrawal.ID, owner, -time.Second)
		expiredReservation := newOutboundReservation(
			account, expiredWithdrawal, models.WithdrawalReservationPurposePrincipal,
			"1", expiredFence, owner,
		)
		if err := db.Omit(clause.Associations).Create(&expiredReservation).Error; err == nil ||
			!strings.Contains(err.Error(), "expired") {
			t.Fatalf("expired signing lease reservation error = %v, want expired rejection", err)
		}
	})

	t.Run("EVM nonce allocation", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := seedOutboundAssetFixture(t, db)
		const owner = "nonce-lease-worker"

		liveWithdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
		liveFence := claimOutboundWithdrawalWithTTL(t, db, liveWithdrawal.ID, owner, 5*time.Minute)
		liveState := createOutboundLeaseGuardNonceState(
			t, db, fixture.BlockchainID, "0x"+strings.Repeat("a", 40), "7",
		)
		liveAllocation := newOutboundLeaseGuardNonceAllocation(liveState, liveWithdrawal, liveFence, owner)
		if err := db.Omit(clause.Associations).Create(&liveAllocation).Error; err != nil {
			t.Fatalf("allocate EVM nonce with live signing lease: %v", err)
		}

		expiredWithdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
		expiredFence := claimOutboundWithdrawalWithTTL(t, db, expiredWithdrawal.ID, owner, -time.Second)
		expiredState := createOutboundLeaseGuardNonceState(
			t, db, fixture.BlockchainID, "0x"+strings.Repeat("b", 40), "11",
		)
		expiredAllocation := newOutboundLeaseGuardNonceAllocation(
			expiredState, expiredWithdrawal, expiredFence, owner,
		)
		if err := db.Omit(clause.Associations).Create(&expiredAllocation).Error; err == nil ||
			!strings.Contains(err.Error(), "expired") {
			t.Fatalf("expired signing lease nonce allocation error = %v, want expired rejection", err)
		}

		var stateAfter models.EVMAccountNonceState
		if err := db.First(&stateAfter, "id = ?", expiredState.ID).Error; err != nil {
			t.Fatalf("reload nonce state after expired allocation: %v", err)
		}
		if stateAfter.NextNonce.String() != "11" || stateAfter.Version != 0 {
			t.Fatalf("expired allocation changed nonce state to nonce/version %s/%d, want 11/0",
				stateAfter.NextNonce.String(), stateAfter.Version)
		}
	})

	t.Run("signed transaction intent uses wall clock inside transaction", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := seedOutboundAssetFixture(t, db)
		const owner = "signing-lease-worker"

		liveWithdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
		liveFence := claimOutboundWithdrawalWithTTL(t, db, liveWithdrawal.ID, owner, 5*time.Minute)
		liveState := createOutboundLeaseGuardNonceState(
			t, db, fixture.BlockchainID, "0x"+strings.Repeat("c", 40), "17",
		)
		liveAllocation := newOutboundLeaseGuardNonceAllocation(liveState, liveWithdrawal, liveFence, owner)
		if err := db.Omit(clause.Associations).Create(&liveAllocation).Error; err != nil {
			t.Fatalf("allocate live intent nonce: %v", err)
		}
		if err := db.First(&liveAllocation, "id = ?", liveAllocation.ID).Error; err != nil {
			t.Fatalf("reload live intent nonce allocation: %v", err)
		}
		liveIntent := newOutboundLeaseGuardSignedIntent(
			liveWithdrawal, liveAllocation, liveFence, owner, 0x01, 'c',
		)
		if err := db.Omit(clause.Associations).Create(&liveIntent).Error; err != nil {
			t.Fatalf("create signed intent with live signing lease: %v", err)
		}

		expiringWithdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
		expiringFence := claimOutboundWithdrawalWithTTL(t, db, expiringWithdrawal.ID, owner, 2*time.Second)
		expiringState := createOutboundLeaseGuardNonceState(
			t, db, fixture.BlockchainID, "0x"+strings.Repeat("d", 40), "23",
		)

		tx := db.Begin()
		if tx.Error != nil {
			t.Fatalf("begin prepare-and-sign transaction: %v", tx.Error)
		}
		defer tx.Rollback()

		expiringAllocation := newOutboundLeaseGuardNonceAllocation(
			expiringState, expiringWithdrawal, expiringFence, owner,
		)
		if err := tx.Omit(clause.Associations).Create(&expiringAllocation).Error; err != nil {
			t.Fatalf("allocate nonce before lease boundary: %v", err)
		}
		if err := tx.First(&expiringAllocation, "id = ?", expiringAllocation.ID).Error; err != nil {
			t.Fatalf("reload expiring nonce allocation: %v", err)
		}
		var transactionStartedBeforeExpiry bool
		if err := tx.Raw(`
			SELECT CURRENT_TIMESTAMP < lease_expires_at
			FROM withdrawals WHERE id = ?
		`, expiringWithdrawal.ID).Scan(&transactionStartedBeforeExpiry).Error; err != nil {
			t.Fatalf("inspect transaction timestamp against lease: %v", err)
		}
		if !transactionStartedBeforeExpiry {
			t.Fatal("prepare-and-sign transaction did not start before lease expiry")
		}
		if err := tx.Exec("SELECT pg_sleep(2.1)").Error; err != nil {
			t.Fatalf("cross signing lease boundary: %v", err)
		}
		var databaseClockExpired bool
		if err := tx.Raw(`
			SELECT clock_timestamp() >= lease_expires_at
			FROM withdrawals WHERE id = ?
		`, expiringWithdrawal.ID).Scan(&databaseClockExpired).Error; err != nil {
			t.Fatalf("inspect database clock against lease: %v", err)
		}
		if !databaseClockExpired {
			t.Fatal("database clock did not cross signing lease boundary")
		}

		expiredIntent := newOutboundLeaseGuardSignedIntent(
			expiringWithdrawal, expiringAllocation, expiringFence, owner, 0x02, 'd',
		)
		if err := tx.Omit(clause.Associations).Create(&expiredIntent).Error; err == nil ||
			!strings.Contains(err.Error(), "expired") {
			t.Fatalf("expired in-transaction signed intent error = %v, want expired rejection", err)
		}
	})
}

func TestOutboundBroadcastAttemptUsesWallClockInsideTransaction(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	const owner = "broadcast-lease-worker"

	withdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
	fence := claimOutboundWithdrawalWithTTL(t, db, withdrawal.ID, owner, 2*time.Second)
	state := createOutboundLeaseGuardNonceState(
		t, db, fixture.BlockchainID, "0x"+strings.Repeat("e", 40), "29",
	)
	allocation := newOutboundLeaseGuardNonceAllocation(state, withdrawal, fence, owner)
	if err := db.Omit(clause.Associations).Create(&allocation).Error; err != nil {
		t.Fatalf("allocate broadcast nonce before lease boundary: %v", err)
	}
	if err := db.First(&allocation, "id = ?", allocation.ID).Error; err != nil {
		t.Fatalf("reload broadcast nonce allocation: %v", err)
	}
	intent := newOutboundLeaseGuardSignedIntent(withdrawal, allocation, fence, owner, 0x03, 'e')
	if err := db.Omit(clause.Associations).Create(&intent).Error; err != nil {
		t.Fatalf("persist signed intent before lease boundary: %v", err)
	}

	tx := db.Begin()
	if tx.Error != nil {
		t.Fatalf("begin broadcast transaction: %v", tx.Error)
	}
	defer tx.Rollback()
	var transactionStartedBeforeExpiry bool
	if err := tx.Raw(`
		SELECT CURRENT_TIMESTAMP < lease_expires_at
		FROM withdrawals WHERE id = ?
	`, withdrawal.ID).Scan(&transactionStartedBeforeExpiry).Error; err != nil {
		t.Fatalf("inspect broadcast transaction timestamp against lease: %v", err)
	}
	if !transactionStartedBeforeExpiry {
		t.Fatal("broadcast transaction did not start before lease expiry")
	}
	if err := tx.Exec("SELECT pg_sleep(2.1)").Error; err != nil {
		t.Fatalf("cross broadcast lease boundary: %v", err)
	}

	attempt := models.OutboundBroadcastAttempt{
		ID: uuid.New(), SignedTransactionIntentID: intent.ID,
		WithdrawalID: withdrawal.ID, BlockchainID: fixture.BlockchainID,
		AttemptNumber: 1, AttemptToken: uuid.New(), WithdrawalFencingToken: fence,
		Provider: "evm-json-rpc", WorkerID: owner,
		Status:      models.OutboundBroadcastAttemptStatusStarted,
		SafeContext: datatypes.JSON([]byte(`{"test":true}`)), StartedAt: time.Now().UTC(),
	}
	if err := tx.Omit(clause.Associations).Create(&attempt).Error; err == nil ||
		!strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired in-transaction broadcast attempt error = %v, want expired rejection", err)
	}
}

func TestOutboundNonceObservationAndAllocationUseWallClock(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	const owner = "nonce-observation-worker"

	withdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
	fence := claimOutboundWithdrawalWithTTL(t, db, withdrawal.ID, owner, 5*time.Minute)
	state := createOutboundLeaseGuardNonceState(
		t, db, fixture.BlockchainID, "0x"+strings.Repeat("f", 40), "31",
	)

	tx := db.Begin()
	if tx.Error != nil {
		t.Fatalf("begin nonce observation transaction: %v", tx.Error)
	}
	defer tx.Rollback()
	if err := tx.Exec("SELECT pg_sleep(0.01)").Error; err != nil {
		t.Fatalf("advance wall clock after transaction start: %v", err)
	}
	var observedAt time.Time
	if err := tx.Raw(`
		UPDATE evm_account_nonce_states
		   SET observed_at = clock_timestamp(),
		       version = version + 1,
		       updated_at = clock_timestamp()
		 WHERE id = ?
		 RETURNING updated_at
	`, state.ID).Scan(&observedAt).Error; err != nil {
		t.Fatalf("persist existing-state pending nonce observation: %v", err)
	}
	if err := tx.Exec("SELECT pg_sleep(0.01)").Error; err != nil {
		t.Fatalf("advance wall clock before nonce allocation: %v", err)
	}

	allocation := newOutboundLeaseGuardNonceAllocation(state, withdrawal, fence, owner)
	if err := tx.Omit(clause.Associations).Create(&allocation).Error; err != nil {
		t.Fatalf("allocate nonce after same-transaction observation: %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatalf("commit nonce observation and allocation: %v", err)
	}

	var reloaded models.EVMAccountNonceState
	if err := db.First(&reloaded, "id = ?", state.ID).Error; err != nil {
		t.Fatalf("reload observed and allocated nonce state: %v", err)
	}
	if reloaded.NextNonce.String() != "32" || reloaded.Version != 2 ||
		!reloaded.UpdatedAt.After(observedAt) {
		t.Fatalf("nonce state after observation/allocation = nonce %s version %d updated %s, want 32/2 after %s",
			reloaded.NextNonce.String(), reloaded.Version, reloaded.UpdatedAt, observedAt)
	}
}

func assertOutboundLiveLeaseGuards(t *testing.T, db *gorm.DB, want bool) {
	t.Helper()
	for _, function := range []struct {
		name       string
		guardCount int
	}{
		{name: "validate_new_withdrawal_reservation()", guardCount: 1},
		{name: "allocate_evm_account_nonce()", guardCount: 1},
		{name: "validate_signed_transaction_intent()", guardCount: 1},
		{name: "validate_new_outbound_broadcast_attempt()", guardCount: 2},
	} {
		var definition string
		if err := db.Raw("SELECT pg_get_functiondef(to_regprocedure(?))", function.name).
			Scan(&definition).Error; err != nil {
			t.Fatalf("inspect %s: %v", function.name, err)
		}
		hasGuard := strings.Count(definition, "lease_expires_at <= clock_timestamp()") == function.guardCount
		if hasGuard != want {
			t.Fatalf("%s live lease guard present = %t, want %t", function.name, hasGuard, want)
		}
		if function.name == "allocate_evm_account_nonce()" {
			usesWallClock := strings.Contains(definition, "updated_at = clock_timestamp()")
			usesTransactionClock := strings.Contains(definition, "updated_at = CURRENT_TIMESTAMP")
			if usesWallClock != want || usesTransactionClock == want {
				t.Fatalf("%s allocator timestamp wall/transaction = %t/%t, want %t/%t",
					function.name, usesWallClock, usesTransactionClock, want, !want)
			}
		}
	}
}

func claimOutboundWithdrawalWithTTL(
	t *testing.T,
	db *gorm.DB,
	withdrawalID uuid.UUID,
	owner string,
	ttl time.Duration,
) int64 {
	t.Helper()
	result := db.Exec(`
		UPDATE withdrawals
		   SET status = 'signing',
		       attempt_count = attempt_count + 1,
		       next_attempt_at = NULL,
		       last_attempt_at = GREATEST(created_at, clock_timestamp()),
		       lease_owner = ?,
		       lease_acquired_at = clock_timestamp() - INTERVAL '1 minute',
		       lease_expires_at = clock_timestamp() + (? * INTERVAL '1 microsecond'),
		       lease_fencing_token = lease_fencing_token + 1,
		       updated_at = GREATEST(created_at, clock_timestamp())
		 WHERE id = ?
	`, owner, ttl.Microseconds(), withdrawalID)
	if result.Error != nil {
		t.Fatalf("claim outbound withdrawal with TTL %s: %v", ttl, result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("claim outbound withdrawal with TTL %s affected %d rows", ttl, result.RowsAffected)
	}
	var lease models.OutboundWithdrawalLease
	if err := db.First(&lease, "id = ?", withdrawalID).Error; err != nil {
		t.Fatalf("reload outbound withdrawal lease: %v", err)
	}
	return lease.LeaseFencingToken
}

func createOutboundLeaseGuardNonceState(
	t *testing.T,
	db *gorm.DB,
	blockchainID uuid.UUID,
	address string,
	nonce string,
) models.EVMAccountNonceState {
	t.Helper()
	state := models.EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: blockchainID, Address: address,
		NextNonce:            ledger.MustParseExactAmount(nonce),
		ObservedPendingNonce: ledger.MustParseExactAmount(nonce),
		ObservedAt:           time.Now().UTC(), Metadata: datatypes.JSON([]byte(`{"test":true}`)),
	}
	if err := db.Omit(clause.Associations).Create(&state).Error; err != nil {
		t.Fatalf("create EVM nonce state: %v", err)
	}
	return state
}

func newOutboundLeaseGuardNonceAllocation(
	state models.EVMAccountNonceState,
	withdrawal models.Withdrawal,
	fence int64,
	owner string,
) models.EVMNonceAllocation {
	return models.EVMNonceAllocation{
		ID: uuid.New(), NonceStateID: state.ID,
		BlockchainID: state.BlockchainID, Address: state.Address,
		WithdrawalID: withdrawal.ID, Generation: 1,
		Nonce: ledger.MustParseExactAmount("0"), AllocationFencingToken: 1,
		WithdrawalFencingToken: fence, AllocatedBy: owner,
		Status:   models.EVMNonceAllocationStatusAllocated,
		Metadata: datatypes.JSON([]byte(`{"test":true}`)),
	}
}

func newOutboundLeaseGuardSignedIntent(
	withdrawal models.Withdrawal,
	allocation models.EVMNonceAllocation,
	fence int64,
	owner string,
	marker byte,
	hashDigit rune,
) models.SignedTransactionIntent {
	signedBytes := []byte{0x02, marker}
	digest := sha256.Sum256(signedBytes)
	return models.SignedTransactionIntent{
		ID: uuid.New(), WithdrawalID: withdrawal.ID,
		ProjectID: withdrawal.ProjectID, BlockchainID: withdrawal.BlockchainID,
		ChainAssetID: withdrawal.ChainAssetID, SigningGeneration: 1,
		WithdrawalFencingToken: fence, Protocol: models.OutboundProtocolEVM,
		ProtocolIdentity: datatypes.JSON([]byte(fmt.Sprintf(
			`{"nonce":%q,"from_address":%q}`,
			allocation.Nonce.String(), allocation.Address,
		))),
		EVMNonceAllocationID:   &allocation.ID,
		TxHash:                 "0x" + strings.Repeat(string(hashDigit), 64),
		SignedTransactionBytes: signedBytes, SignedTransactionSHA256: digest[:],
		Serializer: "eip-1559-rlp-v1", SignerKeyReference: "kms://test/treasury",
		SignerKeyVersion: "1", SignedBy: owner, SignedAt: time.Now().UTC(),
	}
}
