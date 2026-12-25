package schemarules

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestOutboundPreparationWritesRequireLiveSigningLease(t *testing.T) {
	t.Run("withdrawal reservation", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := testutil.SeedOutboundAssetFixture(t, db)
		account := testutil.CreateOutboundAccount(t, db, fixture, fixture.TokenAssetID)
		testutil.CreditOutboundAccount(t, db, account, testutil.MustParseExactAmount("10"))
		const owner = "reservation-lease-worker"

		liveWithdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
		liveFence := claimOutboundWithdrawalWithTTL(t, db, liveWithdrawal.ID, owner, 5*time.Minute)
		liveReservation := testutil.NewOutboundReservation(
			account, liveWithdrawal, models.WithdrawalReservationPurposePrincipal,
			"1", liveFence, owner,
		)
		if err := db.Omit(clause.Associations).Create(&liveReservation).Error; err != nil {
			t.Fatalf("create reservation with live signing lease: %v", err)
		}

		expiredWithdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
		expiredFence := claimOutboundWithdrawalWithTTL(t, db, expiredWithdrawal.ID, owner, -time.Second)
		expiredReservation := testutil.NewOutboundReservation(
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
		fixture := testutil.SeedOutboundAssetFixture(t, db)
		const owner = "nonce-lease-worker"

		liveWithdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
		liveFence := claimOutboundWithdrawalWithTTL(t, db, liveWithdrawal.ID, owner, 5*time.Minute)
		liveState := createOutboundLeaseGuardNonceState(
			t, db, fixture.BlockchainID, "0x"+strings.Repeat("a", 40), "7",
		)
		liveAllocation := newOutboundLeaseGuardNonceAllocation(liveState, liveWithdrawal, liveFence, owner)
		if err := db.Omit(clause.Associations).Create(&liveAllocation).Error; err != nil {
			t.Fatalf("allocate EVM nonce with live signing lease: %v", err)
		}

		expiredWithdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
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

		var stateAfter testutil.EVMAccountNonceState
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
		fixture := testutil.SeedOutboundAssetFixture(t, db)
		const owner = "signing-lease-worker"

		liveWithdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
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

		expiringWithdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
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
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	const owner = "broadcast-lease-worker"

	withdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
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

	attempt := testutil.OutboundBroadcastAttempt{
		ID: uuid.New(), SignedTransactionIntentID: intent.ID,
		WithdrawalID: withdrawal.ID, BlockchainID: fixture.BlockchainID,
		AttemptNumber: 1, AttemptToken: uuid.New(), WithdrawalFencingToken: fence,
		Provider: "evm-json-rpc", WorkerID: owner,
		Status:      testutil.OutboundBroadcastAttemptStatusStarted,
		SafeContext: datatypes.JSON([]byte(`{"test":true}`)), StartedAt: time.Now().UTC(),
	}
	if err := tx.Omit(clause.Associations).Create(&attempt).Error; err == nil ||
		!strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired in-transaction broadcast attempt error = %v, want expired rejection", err)
	}
}

func TestOutboundNonceObservationAndAllocationUseWallClock(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	const owner = "nonce-observation-worker"

	withdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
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
		   SET version = version + 1,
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

	var reloaded testutil.EVMAccountNonceState
	if err := db.First(&reloaded, "id = ?", state.ID).Error; err != nil {
		t.Fatalf("reload observed and allocated nonce state: %v", err)
	}
	if reloaded.NextNonce.String() != "32" || reloaded.Version != 2 ||
		!reloaded.UpdatedAt.After(observedAt) {
		t.Fatalf("nonce state after observation/allocation = nonce %s version %d updated %s, want 32/2 after %s",
			reloaded.NextNonce.String(), reloaded.Version, reloaded.UpdatedAt, observedAt)
	}
}

// Every part of the claim counts, and an answer is never NULL: IF NOT NULL would refuse nothing.
func TestAPayoutsLeaseIsLiveOnlyForTheClaimThatHoldsIt(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	const owner = "lease-holder"
	claimed := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
	fence := claimOutboundWithdrawalWithTTL(t, db, claimed.ID, owner, 5*time.Minute)
	lapsed := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
	lapsedFence := claimOutboundWithdrawalWithTTL(t, db, lapsed.ID, owner, -time.Second)
	queued := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
	for name, claim := range map[string]struct {
		withdrawal, network uuid.UUID
		fence               int64
		owner               string
		live                bool
	}{
		"its claim":       {claimed.ID, fixture.BlockchainID, fence, owner, true},
		"another fence":   {claimed.ID, fixture.BlockchainID, fence + 1, owner, false},
		"another worker":  {claimed.ID, fixture.BlockchainID, fence, "another-worker", false},
		"another network": {claimed.ID, uuid.New(), fence, owner, false},
		"an ended lease":  {lapsed.ID, fixture.BlockchainID, lapsedFence, owner, false},
		"a queued payout": {queued.ID, fixture.BlockchainID, 0, owner, false},
		"no such payout":  {uuid.New(), fixture.BlockchainID, fence, owner, false},
	} {
		var live *bool
		if err := db.Raw(`SELECT public.withdrawal_lease_is_live(?, ?, ?, ?)`,
			claim.withdrawal, claim.network, claim.fence, claim.owner).Row().Scan(&live); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if live == nil || *live != claim.live {
			t.Errorf("%s: live = %v, want %t", name, live, claim.live)
		}
	}
}

// The clock is read once the payout's row is held: a lease live when the wait for it began can be over by then.
func TestALeaseThatEndsWhileItsPayoutIsAwaitedIsNotLive(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	const owner = "waiting-worker"
	withdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
	fence := claimOutboundWithdrawalWithTTL(t, db, withdrawal.ID, owner, 5*time.Second)
	holder := db.Begin()
	defer holder.Rollback()
	testutil.MustExec(t, holder, `SELECT id FROM withdrawals WHERE id = ? FOR UPDATE`, withdrawal.ID)

	type answer struct {
		live bool
		err  error
	}
	answered := make(chan answer, 1)
	go func() {
		var got answer
		got.err = db.Raw(`SELECT public.withdrawal_lease_is_live(?, ?, ?, ?)`,
			withdrawal.ID, fixture.BlockchainID, fence, owner).Row().Scan(&got.live)
		answered <- got
	}()
	testutil.WaitForLockWait(t, db, "withdrawal_lease_is_live")
	var live bool
	if err := db.Raw(`SELECT lease_expires_at > clock_timestamp() FROM withdrawals WHERE id = ?`,
		withdrawal.ID).Row().Scan(&live); err != nil || !live {
		t.Fatalf("the lease was over before the wait for the payout began (%v): nothing is shown", err)
	}
	testutil.MustExec(t, db, `
		SELECT pg_sleep(GREATEST(EXTRACT(EPOCH FROM lease_expires_at - clock_timestamp()) + 0.05, 0)::double precision)
		  FROM withdrawals WHERE id = ?`, withdrawal.ID)
	if err := holder.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if got := <-answered; got.err != nil || got.live {
		t.Fatalf("the lease that ended during the wait is live = %t (%v), want over", got.live, got.err)
	}
}

// Go reads 40001 as a lost lease, so each guard of a signing step refuses another worker's row with it, by its own text.
func TestEachSigningGuardRefusesAnotherWorkersRow(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	const owner, other = "signing-worker", "another-worker"
	account := testutil.CreateOutboundAccount(t, db, fixture, fixture.TokenAssetID)
	testutil.CreditOutboundAccount(t, db, account, testutil.MustParseExactAmount("10"))
	withdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1")
	fence := claimOutboundWithdrawalWithTTL(t, db, withdrawal.ID, owner, 5*time.Minute)
	insert := func(row any) error { return db.Omit(clause.Associations).Create(row).Error }

	reservation := testutil.NewOutboundReservation(account, withdrawal, models.WithdrawalReservationPurposePrincipal,
		"1", fence, other)
	testutil.RequireRefusal(t, insert(&reservation), "40001", "withdrawal reservation was attempted by a stale",
		"hold money for another worker's claim")

	state := createOutboundLeaseGuardNonceState(t, db, fixture.BlockchainID, "0x"+strings.Repeat("9", 40), "41")
	allocation := newOutboundLeaseGuardNonceAllocation(state, withdrawal, fence, other)
	testutil.RequireRefusal(t, insert(&allocation), "40001", "EVM nonce allocation was attempted by a stale",
		"take a nonce for another worker's claim")
	allocation = newOutboundLeaseGuardNonceAllocation(state, withdrawal, fence, owner)
	if err := insert(&allocation); err != nil {
		t.Fatalf("allocate the claim's nonce: %v", err)
	}

	intent := newOutboundLeaseGuardSignedIntent(withdrawal, allocation, fence, other, 0x04, '9')
	testutil.RequireRefusal(t, insert(&intent), "40001", "signed transaction intent was created by a stale",
		"sign for another worker's claim")
	intent = newOutboundLeaseGuardSignedIntent(withdrawal, allocation, fence, owner, 0x04, '9')
	intent.ChainAssetID = fixture.NativeAssetID
	testutil.RequireRefusal(t, insert(&intent), "23503", "fk_signed_transaction_intents_withdrawal",
		"sign the payout in another asset")
	intent.ChainAssetID = withdrawal.ChainAssetID
	if err := insert(&intent); err != nil {
		t.Fatalf("sign the claim's payout: %v", err)
	}

	attempt := testutil.OutboundBroadcastAttempt{
		ID: uuid.New(), SignedTransactionIntentID: intent.ID, WithdrawalID: withdrawal.ID,
		BlockchainID: fixture.BlockchainID, AttemptNumber: 1, AttemptToken: uuid.New(), WithdrawalFencingToken: fence,
		Provider: "evm-json-rpc", WorkerID: other, Status: testutil.OutboundBroadcastAttemptStatusStarted,
		SafeContext: datatypes.JSON([]byte(`{}`)), StartedAt: time.Now().UTC(),
	}
	testutil.RequireRefusal(t, insert(&attempt), "40001", "broadcast attempt was created by a stale",
		"send for another worker's claim")
	attempt.WorkerID = owner
	if err := insert(&attempt); err != nil {
		t.Fatalf("open the claim's broadcast attempt: %v", err)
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
		       last_attempt_at = clock_timestamp(),
		       lease_owner = ?,
		       lease_acquired_at = clock_timestamp() - INTERVAL '1 minute',
		       lease_expires_at = clock_timestamp() + (? * INTERVAL '1 microsecond'),
		       lease_fencing_token = lease_fencing_token + 1,
		       updated_at = clock_timestamp()
		 WHERE id = ?
	`, owner, ttl.Microseconds(), withdrawalID)
	if result.Error != nil {
		t.Fatalf("claim outbound withdrawal with TTL %s: %v", ttl, result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("claim outbound withdrawal with TTL %s affected %d rows", ttl, result.RowsAffected)
	}
	var lease testutil.OutboundWithdrawalLease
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
) testutil.EVMAccountNonceState {
	t.Helper()
	state := testutil.EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: blockchainID, Address: address,
		NextNonce: testutil.MustParseExactAmount(nonce),
	}
	if err := db.Omit(clause.Associations).Create(&state).Error; err != nil {
		t.Fatalf("create EVM nonce state: %v", err)
	}
	return state
}

func newOutboundLeaseGuardNonceAllocation(
	state testutil.EVMAccountNonceState,
	withdrawal models.Withdrawal,
	fence int64,
	owner string,
) testutil.EVMNonceAllocation {
	return testutil.EVMNonceAllocation{
		ID: uuid.New(), NonceStateID: state.ID,
		BlockchainID: state.BlockchainID, Address: state.Address,
		WithdrawalID: withdrawal.ID, Generation: 1,
		Nonce: testutil.MustParseExactAmount("0"), AllocationFencingToken: 1,
		WithdrawalFencingToken: fence, AllocatedBy: owner,
		Status: testutil.EVMNonceAllocationStatusAllocated,
	}
}

func newOutboundLeaseGuardSignedIntent(
	withdrawal models.Withdrawal,
	allocation testutil.EVMNonceAllocation,
	fence int64,
	owner string,
	marker byte,
	hashDigit rune,
) testutil.SignedTransactionIntent {
	signedBytes := []byte{0x02, marker}
	digest := sha256.Sum256(signedBytes)
	return testutil.SignedTransactionIntent{
		ID: uuid.New(), WithdrawalID: withdrawal.ID,
		BlockchainID: withdrawal.BlockchainID,
		ChainAssetID: withdrawal.ChainAssetID, SigningGeneration: 1,
		WithdrawalFencingToken: fence, Protocol: testutil.OutboundProtocolEVM,
		ProtocolIdentity: datatypes.JSON(fmt.Appendf(nil,
			`{"nonce":%q,"from_address":%q}`,
			allocation.Nonce.String(), allocation.Address,
		)),
		EVMNonceAllocationID:   &allocation.ID,
		TxHash:                 "0x" + strings.Repeat(string(hashDigit), 64),
		SignedTransactionBytes: signedBytes, SignedTransactionSHA256: digest[:],
		SignerKeyReference: "kms://test/treasury",
		SignedBy:           owner, SignedAt: time.Now().UTC(),
	}
}
