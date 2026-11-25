package evmoutbound

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/testutil"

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

func TestAcceptBroadcastOutboxConflictRollsBackEverything(t *testing.T) {
	t.Parallel()
	fixture := seedBroadcastFixture(t)
	now := databaseTime(t, fixture.db)
	conflicting := models.OutboxEvent{
		ID:               uuid.New(),
		DeduplicationKey: withdrawalBroadcastEventKey(fixture.prepared.WithdrawalID),
		EventType:        "withdrawal.broadcast", AggregateType: "withdrawal",
		AggregateID: fixture.prepared.WithdrawalID.String(), SchemaVersion: 1,
		Payload:    datatypes.JSON([]byte(`{"fixture":true,"status":"conflicting"}`)),
		OccurredAt: now, AvailableAt: now, CreatedAt: now,
	}
	createModel(t, fixture.db, &conflicting)

	if err := fixture.store.AcceptBroadcast(t.Context(), fixture.prepared, fixture.prepared.TxHash); err == nil {
		t.Fatal("accepted broadcast despite conflicting deterministic outbox key")
	}
	assertInitialBroadcastStateWithOutbox(t, fixture, 1)
	var count int64
	if err := fixture.db.Model(&models.OutboxEvent{}).
		Where("deduplication_key = ?", withdrawalBroadcastEventKey(fixture.prepared.WithdrawalID)).
		Count(&count).Error; err != nil {
		t.Fatalf("count conflicting outbox row: %v", err)
	}
	if count != 1 {
		t.Fatalf("outbox rows after rollback = %d, want only conflicting row", count)
	}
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
	assertAmbiguousBroadcast(t, fixture, safeCode)
}

func TestMarkBroadcastAmbiguousRejectsUnsafeCodeWithoutMutation(t *testing.T) {
	t.Parallel()
	fixture := seedBroadcastFixture(t)
	if err := fixture.store.MarkBroadcastAmbiguous(
		t.Context(), fixture.prepared, "https://user:password@rpc.invalid",
	); !errors.Is(err, ErrInvalidBroadcastResult) {
		t.Fatalf("unsafe code error = %v, want ErrInvalidBroadcastResult", err)
	}
	assertInitialBroadcastState(t, fixture)
}

func TestBroadcastAcceptedVersusAmbiguousIsOneCoherentTerminalResult(t *testing.T) {
	t.Parallel()
	fixture := seedBroadcastFixture(t)
	start := make(chan struct{})
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		<-start
		errs <- fixture.store.AcceptBroadcast(t.Context(), fixture.prepared, fixture.prepared.TxHash)
	}()
	go func() {
		defer workers.Done()
		<-start
		errs <- fixture.store.MarkBroadcastAmbiguous(
			t.Context(), fixture.prepared, "provider_connection_lost",
		)
	}()
	close(start)
	workers.Wait()
	close(errs)

	succeeded, conflicted := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrBroadcastConflict):
			conflicted++
		default:
			t.Fatalf("concurrent transition error = %v", err)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("concurrent transition success/conflict = %d/%d, want 1/1", succeeded, conflicted)
	}

	snapshot := loadBroadcastSnapshot(t, fixture)
	switch snapshot.AttemptStatus {
	case "accepted":
		if snapshot.AllocationStatus != "broadcast" || snapshot.WithdrawalStatus != "broadcast" ||
			snapshot.ReconciliationCases != 0 || snapshot.OutboxEvents != 1 {
			t.Fatalf("incoherent accepted result: %+v", snapshot)
		}
	case "ambiguous":
		if snapshot.AllocationStatus != "reconciliation_required" || snapshot.WithdrawalStatus != "signing" ||
			snapshot.ReconciliationCases != 1 || snapshot.OutboxEvents != 0 {
			t.Fatalf("incoherent ambiguous result: %+v", snapshot)
		}
	default:
		t.Fatalf("concurrent attempt status = %q", snapshot.AttemptStatus)
	}
}

func TestBroadcastResultsNeverExposeSignedBytesOrCredentials(t *testing.T) {
	t.Parallel()
	accepted := seedBroadcastFixture(t)
	if err := accepted.store.AcceptBroadcast(t.Context(), accepted.prepared, accepted.prepared.TxHash); err != nil {
		t.Fatalf("accept broadcast: %v", err)
	}
	var payload string
	if err := accepted.db.Raw(`
		SELECT payload::text FROM outbox_events WHERE deduplication_key = ?
	`, withdrawalBroadcastEventKey(accepted.prepared.WithdrawalID)).Scan(&payload).Error; err != nil {
		t.Fatalf("load accepted payload: %v", err)
	}
	assertBroadcastTextRedacted(t, payload)

	ambiguous := seedBroadcastFixture(t)
	if err := ambiguous.store.MarkBroadcastAmbiguous(
		t.Context(), ambiguous.prepared, "provider_timeout_outcome_unknown",
	); err != nil {
		t.Fatalf("mark ambiguous: %v", err)
	}
	var contexts []string
	if err := ambiguous.db.Raw(`
		SELECT safe_context::text FROM outbound_broadcast_attempts WHERE id = ?
		UNION ALL
		SELECT safe_context::text FROM outbound_reconciliation_cases WHERE broadcast_attempt_id = ?
	`, ambiguous.prepared.BroadcastAttemptID, ambiguous.prepared.BroadcastAttemptID).
		Scan(&contexts).Error; err != nil {
		t.Fatalf("load safe broadcast contexts: %v", err)
	}
	for _, context := range contexts {
		assertBroadcastTextRedacted(t, context)
	}

	unsafe := "https://user:password@rpc.invalid/" + broadcastSignedSecret
	err := ambiguous.store.MarkBroadcastAmbiguous(t.Context(), ambiguous.prepared, unsafe)
	if err == nil {
		t.Fatal("unsafe error classification was accepted")
	}
	assertBroadcastTextRedacted(t, err.Error())
	if strings.Contains(err.Error(), unsafe) {
		t.Fatal("broadcast validation error echoed unsafe input")
	}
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

	now := databaseTime(t, base.db)
	nonceState := EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: base.blockchainID, Address: testSignerAddress,
		NextNonce: testutil.MustParseExactAmount("7"), ObservedPendingNonce: testutil.MustParseExactAmount("7"),
		ObservedAt: now, Metadata: datatypes.JSON([]byte(`{"provider_id":"provider-primary"}`)),
	}
	createModel(t, base.db, &nonceState)
	allocation := EVMNonceAllocation{
		ID: uuid.New(), NonceStateID: nonceState.ID, BlockchainID: base.blockchainID,
		Address: testSignerAddress, WithdrawalID: execution.Lease.WithdrawalID,
		Generation: int64(execution.Lease.AttemptCount), Nonce: testutil.MustParseExactAmount("0"),
		AllocationFencingToken: 1, WithdrawalFencingToken: execution.Lease.FencingToken,
		AllocatedBy: execution.Lease.Owner, Status: EVMNonceAllocationStatusAllocated,
		Metadata: datatypes.JSON([]byte(`{"source":"broadcast_test"}`)),
	}
	createModel(t, base.db, &allocation)
	if err := base.db.First(&allocation, "id = ?", allocation.ID).Error; err != nil {
		t.Fatalf("reload broadcast nonce allocation: %v", err)
	}

	signedAt := databaseTime(t, base.db)
	wire := []byte(broadcastSignedSecret)
	digest := sha256.Sum256(wire)
	txHash := "0x" + strings.Repeat("a", 64)
	intent := SignedTransactionIntent{
		ID: uuid.New(), WithdrawalID: execution.Lease.WithdrawalID,
		BlockchainID: base.blockchainID, ChainAssetID: base.tokenAssetID,
		SigningGeneration:      int64(execution.Lease.AttemptCount),
		WithdrawalFencingToken: execution.Lease.FencingToken,
		Protocol:               OutboundProtocolEVM,
		ProtocolIdentity: datatypes.JSON([]byte(`{"nonce":"7","from_address":"` +
			testSignerAddress + `"}`)),
		EVMNonceAllocationID: &allocation.ID, TxHash: txHash,
		SignedTransactionBytes: wire, SignedTransactionSHA256: digest[:],
		Serializer: "broadcast-test-v1", SignerKeyReference: "kms://secret/broadcast-key?token=hidden",
		SignerKeyVersion: "secret-version", SignedBy: execution.Lease.Owner, SignedAt: signedAt,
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
	attempt := OutboundBroadcastAttempt{
		ID: uuid.New(), SignedTransactionIntentID: intent.ID,
		WithdrawalID: execution.Lease.WithdrawalID, BlockchainID: base.blockchainID,
		AttemptNumber: 1, AttemptToken: uuid.New(),
		WithdrawalFencingToken: execution.Lease.FencingToken,
		Provider:               "provider-primary", WorkerID: execution.Lease.Owner,
		Status:      OutboundBroadcastAttemptStatusStarted,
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
) models.ProjectAssetAccount {
	t.Helper()
	account := models.ProjectAssetAccount{
		ID: uuid.New(), BlockchainID: blockchainID,
		ChainAssetID: assetID, Status: models.ProjectAssetAccountStatusActive,
		Metadata: datatypes.JSON([]byte(`{"test":true}`)),
	}
	createModel(t, db, &account)
	now := databaseTime(t, db)
	audit := models.AuditEvent{
		ID:        uuid.New(),
		ActorType: models.AuditActorTypeAdminUser, ActorID: "broadcast-test-operator",
		Action: "broadcast.fixture.credit", TargetType: "project_asset_account",
		TargetID: account.ID.String(), Metadata: datatypes.JSON([]byte(`{"safe":true}`)),
		OccurredAt: now,
	}
	createModel(t, db, &audit)
	amount := testutil.MustParseExactAmount(credit)
	posting := models.ProjectAssetPosting{
		ID: uuid.New(), ProjectAssetAccountID: account.ID,
		BlockchainID: blockchainID, ChainAssetID: assetID,
		Direction: models.ProjectAssetPostingDirectionCredit,
		Amount:    amount, RawAmount: amount.String(), Role: models.ProjectAssetPostingRoleAdjustment,
		SourceType: models.ProjectAssetPostingSourceOperatorAdjustment, AuditEventID: &audit.ID,
		CreatedBy: "broadcast-test-operator", EffectiveAt: now,
	}
	createModel(t, db, &posting)
	return account
}

func seedBroadcastReservation(
	t *testing.T,
	db *gorm.DB,
	account models.ProjectAssetAccount,
	lease Lease,
	purpose models.WithdrawalReservationPurpose,
	value string,
) WithdrawalReservation {
	t.Helper()
	amount := testutil.MustParseExactAmount(value)
	reservation := WithdrawalReservation{
		ID: uuid.New(), WithdrawalID: lease.WithdrawalID, ProjectAssetAccountID: account.ID,
		BlockchainID: account.BlockchainID, ChainAssetID: account.ChainAssetID,
		Purpose: purpose, Generation: int64(lease.AttemptCount), Amount: amount, RawAmount: amount.String(),
		Status: models.WithdrawalReservationStatusActive, WithdrawalFencingToken: lease.FencingToken,
		ReservationToken: uuid.New(), ReservedBy: lease.Owner,
	}
	createModel(t, db, &reservation)
	return reservation
}

type broadcastSnapshot struct {
	AttemptStatus       string
	AllocationStatus    string
	WithdrawalStatus    string
	WithdrawalTxHash    *string
	WithdrawalBroadcast *time.Time
	LeaseOwner          *string
	ActiveReservations  int64
	ReconciliationCases int64
	OutboxEvents        int64
}

func loadBroadcastSnapshot(t *testing.T, fixture broadcastFixture) broadcastSnapshot {
	t.Helper()
	var snapshot broadcastSnapshot
	if err := fixture.db.Raw(`
		SELECT attempt.status AS attempt_status,
		       allocation.status AS allocation_status,
		       withdrawal.status AS withdrawal_status,
		       withdrawal.tx_hash AS withdrawal_tx_hash,
		       withdrawal.broadcast_at AS withdrawal_broadcast,
		       withdrawal.lease_owner
		  FROM outbound_broadcast_attempts AS attempt
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.id = ?
		  JOIN withdrawals AS withdrawal
		    ON withdrawal.id = attempt.withdrawal_id
		 WHERE attempt.id = ?
	`, fixture.prepared.NonceAllocationID, fixture.prepared.BroadcastAttemptID).
		Scan(&snapshot).Error; err != nil {
		t.Fatalf("load broadcast snapshot: %v", err)
	}
	if err := fixture.db.Model(&WithdrawalReservation{}).
		Where("withdrawal_id = ? AND status = 'active'", fixture.prepared.WithdrawalID).
		Count(&snapshot.ActiveReservations).Error; err != nil {
		t.Fatalf("count active broadcast reservations: %v", err)
	}
	if err := fixture.db.Model(&OutboundReconciliationCase{}).
		Where("broadcast_attempt_id = ?", fixture.prepared.BroadcastAttemptID).
		Count(&snapshot.ReconciliationCases).Error; err != nil {
		t.Fatalf("count broadcast reconciliation cases: %v", err)
	}
	if err := fixture.db.Model(&models.OutboxEvent{}).
		Where("deduplication_key = ?", withdrawalBroadcastEventKey(fixture.prepared.WithdrawalID)).
		Count(&snapshot.OutboxEvents).Error; err != nil {
		t.Fatalf("count broadcast outbox events: %v", err)
	}
	return snapshot
}

func assertInitialBroadcastState(t *testing.T, fixture broadcastFixture) {
	t.Helper()
	assertInitialBroadcastStateWithOutbox(t, fixture, 0)
}

func assertInitialBroadcastStateWithOutbox(t *testing.T, fixture broadcastFixture, outboxEvents int64) {
	t.Helper()
	snapshot := loadBroadcastSnapshot(t, fixture)
	if snapshot.AttemptStatus != "started" || snapshot.AllocationStatus != "signed" ||
		snapshot.WithdrawalStatus != "signing" || snapshot.WithdrawalTxHash != nil ||
		snapshot.WithdrawalBroadcast != nil || snapshot.LeaseOwner == nil ||
		snapshot.ActiveReservations != 2 || snapshot.ReconciliationCases != 0 ||
		snapshot.OutboxEvents != outboxEvents {
		t.Fatalf("initial broadcast state changed: %+v", snapshot)
	}
}

func assertAcceptedBroadcast(t *testing.T, fixture broadcastFixture, before, after time.Time) {
	t.Helper()
	snapshot := loadBroadcastSnapshot(t, fixture)
	if snapshot.AttemptStatus != "accepted" || snapshot.AllocationStatus != "broadcast" ||
		snapshot.WithdrawalStatus != "broadcast" || snapshot.WithdrawalTxHash == nil ||
		*snapshot.WithdrawalTxHash != fixture.prepared.TxHash || snapshot.WithdrawalBroadcast == nil ||
		snapshot.WithdrawalBroadcast.Before(before) || snapshot.WithdrawalBroadcast.After(after) ||
		snapshot.LeaseOwner != nil || snapshot.ActiveReservations != 2 ||
		snapshot.ReconciliationCases != 0 || snapshot.OutboxEvents != 1 {
		t.Fatalf("accepted broadcast state = %+v", snapshot)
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
	if payload["withdrawal_id"] != fixture.prepared.WithdrawalID.String() ||
		payload["tx_hash"] != fixture.prepared.TxHash || payload["status"] != "broadcast" {
		t.Fatalf("withdrawal broadcast payload = %#v", payload)
	}
}

func assertAmbiguousBroadcast(t *testing.T, fixture broadcastFixture, safeCode string) {
	t.Helper()
	snapshot := loadBroadcastSnapshot(t, fixture)
	if snapshot.AttemptStatus != "ambiguous" || snapshot.AllocationStatus != "reconciliation_required" ||
		snapshot.WithdrawalStatus != "signing" || snapshot.WithdrawalTxHash != nil ||
		snapshot.WithdrawalBroadcast != nil || snapshot.LeaseOwner == nil ||
		snapshot.ActiveReservations != 2 || snapshot.ReconciliationCases != 1 ||
		snapshot.OutboxEvents != 0 {
		t.Fatalf("ambiguous broadcast state = %+v", snapshot)
	}
	var row struct {
		Status            string
		ReasonCode        string  `gorm:"column:reason_code"`
		LastSafeErrorCode *string `gorm:"column:last_safe_error_code"`
		SafeContext       string  `gorm:"column:safe_context"`
	}
	if err := fixture.db.Raw(`
		SELECT status, reason_code, last_safe_error_code, safe_context::text AS safe_context
		  FROM outbound_reconciliation_cases
		 WHERE broadcast_attempt_id = ?
	`, fixture.prepared.BroadcastAttemptID).Scan(&row).Error; err != nil {
		t.Fatalf("load broadcast reconciliation case: %v", err)
	}
	if row.Status != "pending" || row.ReasonCode != "ambiguous_broadcast" ||
		row.LastSafeErrorCode == nil || *row.LastSafeErrorCode != safeCode ||
		!json.Valid([]byte(row.SafeContext)) {
		t.Fatalf("broadcast reconciliation case = %+v", row)
	}
	assertBroadcastTextRedacted(t, row.SafeContext)
}

func assertBroadcastTextRedacted(t *testing.T, value string) {
	t.Helper()
	for _, secret := range []string{
		broadcastSignedSecret, "kms://secret", "secret-version", "user:password", "signed_transaction_bytes",
	} {
		if strings.Contains(value, secret) {
			t.Fatalf("broadcast text exposed forbidden value %q: %s", secret, value)
		}
	}
}
