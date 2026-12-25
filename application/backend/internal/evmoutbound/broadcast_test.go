package evmoutbound

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const broadcastSignedSecret = "signed-wire-super-secret"

type broadcastFixture struct {
	db       *gorm.DB
	store    *Store
	prepared PreparedSignedAttempt
	lease    Lease
}

func TestAcceptBroadcastHappyPathAndIdempotency(t *testing.T) {
	t.Parallel()
	fixture := seedBroadcastFixture(t)
	before := databaseTime(t, fixture.db)
	if err := fixture.store.AcceptBroadcast(t.Context(), fixture.prepared, fixture.prepared.TxHash); err != nil {
		t.Fatalf("accept broadcast: %v", err)
	}
	after := databaseTime(t, fixture.db)
	assertAcceptedBroadcast(t, fixture, before, after)

	if err := fixture.store.AcceptBroadcast(t.Context(), fixture.prepared, fixture.prepared.TxHash); err != nil {
		t.Fatalf("replay accepted broadcast: %v", err)
	}
	if err := fixture.store.MarkBroadcastAmbiguous(t.Context(), fixture.prepared, "late_timeout"); !errors.Is(err, ErrBroadcastConflict) {
		t.Fatalf("ambiguous after accept error = %v, want ErrBroadcastConflict", err)
	}
	assertAcceptedBroadcast(t, fixture, before, after)
}

func TestAcceptBroadcastRejectsMismatchedHashAndTokenWithoutMutation(t *testing.T) {
	t.Parallel()
	t.Run("provider hash", func(t *testing.T) {
		fixture := seedBroadcastFixture(t)
		wrongHash := "0x" + strings.Repeat("f", 64)
		if wrongHash == fixture.prepared.TxHash {
			wrongHash = "0x" + strings.Repeat("e", 64)
		}
		if err := fixture.store.AcceptBroadcast(t.Context(), fixture.prepared, wrongHash); !errors.Is(err, ErrBroadcastConflict) {
			t.Fatalf("mismatched hash error = %v, want ErrBroadcastConflict", err)
		}
		assertInitialBroadcastState(t, fixture)
	})

	t.Run("attempt token", func(t *testing.T) {
		fixture := seedBroadcastFixture(t)
		mismatched := fixture.prepared
		mismatched.BroadcastAttemptToken = uuid.New()
		if err := fixture.store.AcceptBroadcast(t.Context(), mismatched, mismatched.TxHash); !errors.Is(err, ErrBroadcastConflict) {
			t.Fatalf("mismatched token error = %v, want ErrBroadcastConflict", err)
		}
		assertInitialBroadcastState(t, fixture)
	})
}

func TestMarkBroadcastAmbiguousCreatesOneDurableCaseAndIsIdempotent(t *testing.T) {
	t.Parallel()
	fixture := seedBroadcastFixture(t)
	const safeCode = "provider_timeout_outcome_unknown"
	if err := fixture.store.MarkBroadcastAmbiguous(t.Context(), fixture.prepared, safeCode); err != nil {
		t.Fatalf("mark broadcast ambiguous: %v", err)
	}
	assertAmbiguousBroadcast(t, fixture, safeCode)

	if err := fixture.store.MarkBroadcastAmbiguous(t.Context(), fixture.prepared, safeCode); err != nil {
		t.Fatalf("replay ambiguous broadcast: %v", err)
	}
	if err := fixture.store.AcceptBroadcast(t.Context(), fixture.prepared, fixture.prepared.TxHash); !errors.Is(err, ErrBroadcastConflict) {
		t.Fatalf("accept after ambiguous error = %v, want ErrBroadcastConflict", err)
	}
	assertAmbiguousBroadcast(t, fixture, safeCode)
}

func TestMarkBroadcastAmbiguousRejectsUnsafeCodeWithoutMutation(t *testing.T) {
	t.Parallel()
	fixture := seedBroadcastFixture(t)
	err := fixture.store.MarkBroadcastAmbiguous(t.Context(), fixture.prepared, "https://user:password@rpc.invalid")
	if !errors.Is(err, ErrInvalidBroadcastResult) {
		t.Fatalf("unsafe code error = %v, want ErrInvalidBroadcastResult", err)
	}
	assertBroadcastTextRedacted(t, err.Error())
	assertInitialBroadcastState(t, fixture)
}

func seedBroadcastFixture(t *testing.T) broadcastFixture {
	t.Helper()
	return seedBroadcastFixtureOn(t, "", "")
}

func seedBroadcastFixtureOn(t *testing.T, chainCode, reference string) broadcastFixture {
	t.Helper()
	base := seedStoreFixture(t, fixtureOptions{
		withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
		chainCode: chainCode, reference: reference,
	})
	execution, err := base.store.claimAllNetworks(t.Context(), "broadcast-worker", 5*time.Minute)
	if err != nil {
		t.Fatalf("claim broadcast fixture: %v", err)
	}

	principalAccount := seedBroadcastAccount(t, base.db, base.blockchainID, base.tokenAssetID, "100")
	feeAccount := seedBroadcastAccount(t, base.db, base.blockchainID, base.nativeAssetID, "1")
	principal := seedBroadcastReservation(
		t, base.db, principalAccount, execution.Lease,
		models.WithdrawalReservationPurposePrincipal, "1.25",
	)
	fee := seedBroadcastReservation(
		t, base.db, feeAccount, execution.Lease,
		models.WithdrawalReservationPurposeNetworkFee, "0.0001",
	)

	nonceState := testutil.EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: base.blockchainID, Address: testSignerAddress,
		NextNonce: testutil.MustParseExactAmount("7"),
	}
	createModel(t, base.db, &nonceState)
	allocation := testutil.EVMNonceAllocation{
		ID: uuid.New(), NonceStateID: nonceState.ID, BlockchainID: base.blockchainID,
		Address: testSignerAddress, WithdrawalID: execution.Lease.WithdrawalID,
		Generation: int64(execution.Lease.AttemptCount), Nonce: testutil.MustParseExactAmount("0"),
		AllocationFencingToken: 1, WithdrawalFencingToken: execution.Lease.FencingToken,
		AllocatedBy: execution.Lease.Owner, Status: testutil.EVMNonceAllocationStatusAllocated,
	}
	createModel(t, base.db, &allocation)
	if err := base.db.First(&allocation, "id = ?", allocation.ID).Error; err != nil {
		t.Fatalf("reload broadcast nonce allocation: %v", err)
	}

	signedAt := databaseTime(t, base.db)
	wire := []byte(broadcastSignedSecret)
	digest := sha256.Sum256(wire)
	txHash := "0x" + strings.Repeat("a", 64)
	intent := testutil.SignedTransactionIntent{
		ID: uuid.New(), WithdrawalID: execution.Lease.WithdrawalID,
		BlockchainID: base.blockchainID, ChainAssetID: base.tokenAssetID,
		SigningGeneration:      int64(execution.Lease.AttemptCount),
		WithdrawalFencingToken: execution.Lease.FencingToken,
		Protocol:               testutil.OutboundProtocolEVM,
		ProtocolIdentity: datatypes.JSON([]byte(`{"nonce":"7","from_address":"` +
			testSignerAddress + `"}`)),
		EVMNonceAllocationID: &allocation.ID, TxHash: txHash,
		SignedTransactionBytes: wire, SignedTransactionSHA256: digest[:],
		SignerKeyReference: "kms://secret/broadcast-key?token=hidden",
		SignedBy:           execution.Lease.Owner, SignedAt: signedAt,
	}
	createModel(t, base.db, &intent)
	result := base.db.Exec(`
		UPDATE evm_nonce_allocations
		   SET status = 'signed', signed_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'allocated'
	`, signedAt, signedAt, allocation.ID)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("mark broadcast allocation signed rows=%d error=%v", result.RowsAffected, result.Error)
	}

	startedAt := databaseTime(t, base.db)
	attempt := testutil.OutboundBroadcastAttempt{
		ID: uuid.New(), SignedTransactionIntentID: intent.ID,
		WithdrawalID: execution.Lease.WithdrawalID, BlockchainID: base.blockchainID,
		AttemptNumber: 1, AttemptToken: uuid.New(),
		WithdrawalFencingToken: execution.Lease.FencingToken,
		Provider:               "provider-primary", WorkerID: execution.Lease.Owner,
		Status:      testutil.OutboundBroadcastAttemptStatusStarted,
		SafeContext: datatypes.JSON([]byte(broadcastAttemptInitialSafeContext)),
		StartedAt:   startedAt,
	}
	createModel(t, base.db, &attempt)

	prepared := PreparedSignedAttempt{
		WithdrawalID:           execution.Lease.WithdrawalID,
		PrincipalReservationID: principal.ID, PrincipalReservationToken: principal.ReservationToken,
		FeeReservationID: fee.ID, FeeReservationToken: fee.ReservationToken,
		PrincipalAmount: "1.25", PrincipalAmountAtomic: "1250000",
		MaximumFeeAmount: "0.0001", MaximumFeeAtomic: "100000000000000",
		NonceStateID: nonceState.ID, NonceAllocationID: allocation.ID,
		AllocationFencingToken: allocation.AllocationFencingToken, Nonce: 7,
		SignedTransactionIntentID: intent.ID,
		BroadcastAttemptID:        attempt.ID, BroadcastAttemptToken: attempt.AttemptToken,
		ProviderID: attempt.Provider, AttemptNumber: attempt.AttemptNumber,
		TxHash: txHash, SignedTransactionSHA256: digest,
		SignedAt: signedAt, BroadcastStartedAt: startedAt,
		signedTransactionBytes: wire,
	}
	return broadcastFixture{db: base.db, store: base.store, prepared: prepared, lease: execution.Lease}
}

func seedBroadcastAccount(
	t *testing.T,
	db *gorm.DB,
	blockchainID, assetID uuid.UUID,
	credit string,
) models.LedgerAccount {
	t.Helper()
	account := models.LedgerAccount{
		ID: uuid.New(), BlockchainID: blockchainID,
		ChainAssetID: assetID, Status: models.LedgerAccountStatusActive,
		Metadata: datatypes.JSON([]byte(`{"test":true}`)),
	}
	createModel(t, db, &account)
	now := databaseTime(t, db)
	audit := models.AuditEvent{
		ID:        uuid.New(),
		ActorType: models.AuditActorTypeAdminUser, ActorID: "broadcast-test-operator",
		Action: "broadcast.fixture.credit", TargetType: "ledger_account",
		TargetID: account.ID.String(), Metadata: datatypes.JSON([]byte(`{"safe":true}`)),
		OccurredAt: now,
	}
	createModel(t, db, &audit)
	amount := testutil.MustParseExactAmount(credit)
	posting := models.LedgerPosting{
		ID: uuid.New(), LedgerAccountID: account.ID,
		BlockchainID: blockchainID, ChainAssetID: assetID,
		Direction: models.LedgerPostingDirectionCredit,
		Amount:    amount, Role: models.LedgerPostingRoleAdjustment,
		SourceType: models.LedgerPostingSourceOperatorAdjustment, AuditEventID: &audit.ID,
		CreatedBy: "broadcast-test-operator", EffectiveAt: now,
	}
	createModel(t, db, &posting)
	return account
}

func seedBroadcastReservation(
	t *testing.T,
	db *gorm.DB,
	account models.LedgerAccount,
	lease Lease,
	purpose models.WithdrawalReservationPurpose,
	value string,
) testutil.WithdrawalReservation {
	t.Helper()
	amount := testutil.MustParseExactAmount(value)
	reservation := testutil.WithdrawalReservation{
		ID: uuid.New(), WithdrawalID: lease.WithdrawalID, LedgerAccountID: account.ID,
		BlockchainID: account.BlockchainID, ChainAssetID: account.ChainAssetID,
		Purpose: purpose, Generation: int64(lease.AttemptCount), Amount: amount,
		Status: models.WithdrawalReservationStatusActive, WithdrawalFencingToken: lease.FencingToken,
		ReservationToken: uuid.New(), ReservedBy: lease.Owner,
	}
	createModel(t, db, &reservation)
	return reservation
}

// The lifecycle trigger's key for a payout's payout.broadcast.
func withdrawalBroadcastEventKey(withdrawalID uuid.UUID) string {
	return "withdrawal:" + withdrawalID.String() + ":withdrawal.broadcast"
}

func assertInitialBroadcastState(t *testing.T, fixture broadcastFixture) {
	t.Helper()
	requirePayoutRows(t, fixture.db, fixture.prepared.WithdrawalID, "the initial broadcast state", map[string]string{
		"last.id": fixture.prepared.BroadcastAttemptID.String(), "last.status": "started", "nonce.status": "signed",
		"payout.status": "signing", "payout.tx_hash": "-", "payout.broadcast_at": "-", "payout.lease_owner": "set",
		"count.holds": "2", "count.cases": "0", "count.broadcast_events": "0",
	})
}

func assertAcceptedBroadcast(t *testing.T, fixture broadcastFixture, before, after time.Time) {
	t.Helper()
	rows := requirePayoutRows(t, fixture.db, fixture.prepared.WithdrawalID, "an accepted broadcast", map[string]string{
		"last.id": fixture.prepared.BroadcastAttemptID.String(), "last.status": "accepted", "nonce.status": "broadcast",
		"payout.status": "broadcast", "payout.tx_hash": fixture.prepared.TxHash, "payout.lease_owner": "-",
		"count.holds": "2", "count.cases": "0", "count.broadcast_events": "1",
	})
	if at, err := time.Parse(time.RFC3339Nano, rows["payout.broadcast_at"]); err != nil || at.Before(before) || at.After(after) {
		t.Fatalf("broadcast at %s (%v), want between %s and %s", rows["payout.broadcast_at"], err, before, after)
	}
	var encodedPayload string
	if err := fixture.db.Raw(`
		SELECT payload::text FROM outbox_events WHERE deduplication_key = ?
	`, withdrawalBroadcastEventKey(fixture.prepared.WithdrawalID)).Scan(&encodedPayload).Error; err != nil {
		t.Fatalf("load withdrawal broadcast payload: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(encodedPayload), &payload); err != nil {
		t.Fatalf("decode withdrawal broadcast payload: %v", err)
	}
	if payload["payout_id"] != fixture.prepared.WithdrawalID.String() ||
		payload["tx_hash"] != fixture.prepared.TxHash || payload["status"] != "broadcast" {
		t.Fatalf("withdrawal broadcast payload = %#v", payload)
	}
}

func assertAmbiguousBroadcast(t *testing.T, fixture broadcastFixture, safeCode string) {
	t.Helper()
	rows := requirePayoutRows(t, fixture.db, fixture.prepared.WithdrawalID, "an ambiguous broadcast", map[string]string{
		"last.id": fixture.prepared.BroadcastAttemptID.String(), "last.status": "ambiguous",
		"nonce.status": "reconciliation_required", "payout.status": "signing", "payout.tx_hash": "-",
		"payout.broadcast_at": "-", "payout.lease_owner": "set", "count.holds": "2", "count.cases": "1",
		"count.broadcast_events": "0", "case.broadcast_attempt_id": "=last.id", "case.status": "pending",
		"case.reason_code": "ambiguous_broadcast", "case.last_safe_error_code": safeCode,
	})
	assertBroadcastTextRedacted(t, rows["case.safe_context"]+rows["last.safe_context"])
}

func assertBroadcastTextRedacted(t *testing.T, value string) {
	t.Helper()
	for _, secret := range []string{
		broadcastSignedSecret, "kms://secret", "user:password", "signed_transaction_bytes",
	} {
		if strings.Contains(value, secret) {
			t.Fatalf("broadcast text exposed forbidden value %q: %s", secret, value)
		}
	}
}
