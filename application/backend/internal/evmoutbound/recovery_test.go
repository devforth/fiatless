package evmoutbound

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Must outlive the seed's own claim-and-prepare on a loaded host; tests wait it out, so keep it modest.
const recoveryTestLease = 5 * time.Second

type recoveryPreparedFixture struct {
	preparationFixture
	execution *Execution
	prepared  PreparedSignedAttempt
}

func TestRecoverExpiredPreparedAttemptUsesDBClockAndPreservesEvidence(t *testing.T) {
	t.Parallel()
	fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)

	if err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "recovery-worker"); err != nil {
		t.Fatalf("live lease recovery: %v", err)
	}
	assertRecoveryInitialState(t, fixture)

	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.prepared.WithdrawalID)
	if err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "recovery-worker"); err != nil {
		t.Fatalf("expired prepared-attempt recovery: %v", err)
	}
	assertRecoveryDurableState(t, fixture, "recovery-worker", false)

	if err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "recovery-worker"); err != nil {
		t.Fatalf("replay recovery with no work: %v", err)
	}
	assertRecoveryDurableState(t, fixture, "recovery-worker", false)
}

func TestRecoverExpiredPreparedAttemptIsReplicaSafe(t *testing.T) {
	t.Parallel()
	fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)
	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.prepared.WithdrawalID)
	second, err := NewStore(fixture.db)
	if err != nil {
		t.Fatalf("create second recovery store: %v", err)
	}

	start := make(chan struct{})
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	for _, store := range []*Store{fixture.store, second} {
		workers.Go(func() {
			<-start
			errs <- store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "replica-recovery")
		})
	}
	close(start)
	workers.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("replica recovery: %v", err)
		}
	}
	assertRecoveryDurableState(t, fixture, "replica-recovery", false)
}

func TestRecoverExpiredPreparedAttemptIgnoresTerminalAndReconciliationOwnedAttempts(t *testing.T) {
	t.Parallel()
	t.Run("accepted withdrawal", func(t *testing.T) {
		fixture := seedRecoveryPreparedFixture(t, 5*time.Minute)
		if err := fixture.store.AcceptBroadcast(
			t.Context(), fixture.prepared, fixture.prepared.TxHash,
		); err != nil {
			t.Fatalf("accept prepared broadcast: %v", err)
		}
		if err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "recovery-worker"); err != nil {
			t.Fatalf("accepted withdrawal recovery: %v", err)
		}
		var attempt OutboundBroadcastAttempt
		if err := fixture.db.First(&attempt, "id = ?", fixture.prepared.BroadcastAttemptID).Error; err != nil {
			t.Fatalf("load accepted attempt: %v", err)
		}
		if attempt.Status != OutboundBroadcastAttemptStatusAccepted {
			t.Fatalf("accepted attempt status = %q", attempt.Status)
		}
		assertRecoveryCaseCount(t, fixture.db, fixture.prepared.WithdrawalID, 0)
	})

	t.Run("reconciliation-owned attempt", func(t *testing.T) {
		fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)
		if err := fixture.store.MarkBroadcastAmbiguous(
			t.Context(), fixture.prepared, "provider_timeout_outcome_unknown",
		); err != nil {
			t.Fatalf("mark initial attempt ambiguous: %v", err)
		}
		var reconciliation OutboundReconciliationCase
		if err := fixture.db.First(
			&reconciliation, "broadcast_attempt_id = ?", fixture.prepared.BroadcastAttemptID,
		).Error; err != nil {
			t.Fatalf("load reconciliation case: %v", err)
		}
		now := databaseTime(t, fixture.db)
		result := fixture.db.Exec(`
			UPDATE outbound_reconciliation_cases
			   SET status = 'running', attempt_count = 1, next_attempt_at = NULL,
			       last_attempt_at = ?, lease_owner = 'reconciliation-worker',
			       lease_acquired_at = ?, lease_expires_at = ?,
			       lease_fencing_token = 1, updated_at = ?
			 WHERE id = ? AND status = 'pending'
		`, now, now, now.Add(time.Minute), now, reconciliation.ID)
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("claim reconciliation case rows=%d err=%v", result.RowsAffected, result.Error)
		}
		fence := int64(1)
		attempt := OutboundBroadcastAttempt{
			ID: uuid.New(), SignedTransactionIntentID: fixture.prepared.SignedTransactionIntentID,
			WithdrawalID: fixture.prepared.WithdrawalID,
			BlockchainID: fixture.blockchainID, AttemptNumber: 2, AttemptToken: uuid.New(),
			WithdrawalFencingToken: fixture.execution.Lease.FencingToken,
			ReconciliationCaseID:   &reconciliation.ID, ReconciliationFencingToken: &fence,
			Provider: "evm-json-rpc-primary", WorkerID: "reconciliation-worker",
			Status: OutboundBroadcastAttemptStatusStarted,
			SafeContext: datatypes.JSON([]byte(
				`{"exact_persisted_bytes":true,"phase":"reconciliation_rebroadcast"}`,
			)),
			StartedAt: now,
		}
		createModel(t, fixture.db, &attempt)

		waitForRecoveryLeaseExpiry(t, fixture.db, fixture.prepared.WithdrawalID)
		if err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "recovery-worker"); err != nil {
			t.Fatalf("reconciliation-owned recovery: %v", err)
		}
		var reloaded OutboundBroadcastAttempt
		if err := fixture.db.First(&reloaded, "id = ?", attempt.ID).Error; err != nil {
			t.Fatalf("reload reconciliation attempt: %v", err)
		}
		if reloaded.Status != OutboundBroadcastAttemptStatusStarted ||
			reloaded.ReconciliationCaseID == nil || *reloaded.ReconciliationCaseID != reconciliation.ID {
			t.Fatalf("reconciliation-owned attempt changed: %+v", reloaded)
		}
		assertRecoveryCaseCount(t, fixture.db, fixture.prepared.WithdrawalID, 1)
	})
}

func TestRecoverExpiredPreparedAttemptMalformedEvidenceRequestsAttentionWithoutLeaks(t *testing.T) {
	t.Parallel()
	fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)
	const secret = "recovery-signed-wire-super-secret"
	setRecoveryTrigger(t, fixture.db, "signed_transaction_intents_immutable", false)
	t.Cleanup(func() {
		setRecoveryTrigger(t, fixture.db, "signed_transaction_intents_immutable", true)
	})
	if err := fixture.db.Exec(`
		UPDATE signed_transaction_intents
		   SET signed_transaction_bytes = ?, signed_transaction_sha256 = ?
		 WHERE id = ?
	`, []byte(secret), make([]byte, 32), fixture.prepared.SignedTransactionIntentID).Error; err != nil {
		t.Fatalf("corrupt signed evidence fixture: %v", err)
	}
	setRecoveryTrigger(t, fixture.db, "signed_transaction_intents_immutable", true)

	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.prepared.WithdrawalID)
	if err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "recovery-worker"); err != nil {
		t.Fatalf("recover malformed signed evidence: %v", err)
	}
	assertRecoveryDurableState(t, fixture, "recovery-worker", true)

	var persisted []byte
	if err := fixture.db.Raw(`
		SELECT signed_transaction_bytes FROM signed_transaction_intents WHERE id = ?
	`, fixture.prepared.SignedTransactionIntentID).Row().Scan(&persisted); err != nil {
		t.Fatalf("load preserved malformed bytes: %v", err)
	}
	if !bytes.Equal(persisted, []byte(secret)) {
		t.Fatal("malformed immutable signed bytes were changed")
	}
	invalidActor := strings.Repeat(secret, 10)
	err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), invalidActor)
	if !errors.Is(err, ErrInvalidPreparedRecovery) || strings.Contains(err.Error(), secret) {
		t.Fatalf("invalid recovery actor error = %v", err)
	}
}

func TestRecoverExpiredPreparedAttemptStructuralCorruptionReturnsSafeErrorWithoutMutation(t *testing.T) {
	t.Parallel()
	fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)
	const secret = "recovery-structural-secret"
	setRecoveryTrigger(t, fixture.db, "outbound_broadcast_attempts_identity_guard", false)
	t.Cleanup(func() {
		setRecoveryTrigger(t, fixture.db, "outbound_broadcast_attempts_identity_guard", true)
	})
	if err := fixture.db.Exec(`
		UPDATE outbound_broadcast_attempts SET safe_context = ?::jsonb WHERE id = ?
	`, `{"secret":"`+secret+`"}`, fixture.prepared.BroadcastAttemptID).Error; err != nil {
		t.Fatalf("corrupt structural recovery fixture: %v", err)
	}
	setRecoveryTrigger(t, fixture.db, "outbound_broadcast_attempts_identity_guard", true)

	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.prepared.WithdrawalID)
	err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "recovery-worker")
	if !errors.Is(err, ErrInvalidPreparedRecoveryEvidence) || strings.Contains(err.Error(), secret) {
		t.Fatalf("structural recovery error = %v", err)
	}
	assertRecoveryInitialState(t, fixture)
}

// One payout whose prepared rows contradict each other is named every cycle, but the prepared attempt on another of the
// worker's networks and its unsigned claims still recover behind it.
func TestAContradictoryPreparedAttemptHoldsNoRecoveryBehindIt(t *testing.T) {
	t.Parallel()
	corrupt := seedRecoveryPreparedFixture(t, recoveryTestLease)
	other := prepareRecoveryFixture(t, seedPreparationNetwork(t, corrupt.db, "10"), recoveryTestLease)
	setRecoveryTrigger(t, corrupt.db, "outbound_broadcast_attempts_identity_guard", false)
	if err := corrupt.db.Exec(`UPDATE outbound_broadcast_attempts SET safe_context = '{"torn":true}'::jsonb
		WHERE id = ?`, corrupt.prepared.BroadcastAttemptID).Error; err != nil {
		t.Fatalf("corrupt the first payout's attempt: %v", err)
	}
	setRecoveryTrigger(t, corrupt.db, "outbound_broadcast_attempts_identity_guard", true)
	third := seedPreparationNetwork(t, corrupt.db, "137")
	fundPreparationAccount(t, third, third.nativeAssetID, "2")
	unsignedID := createPreparationWithdrawal(t, third, third.nativeAssetID, "0.5")
	unsigned := claimPreparationWithdrawal(t, third, unsignedID, recoveryTestLease)
	waitForRecoveryLeaseExpiry(t, corrupt.db, unsigned.Lease.WithdrawalID)

	worker := newNetworkScopedWorker(t, corrupt.store, corrupt.blockchainID, "two-network-recoverer")
	worker.networkIDs = []uuid.UUID{corrupt.blockchainID, other.blockchainID, third.blockchainID}
	err := worker.RecoverExpired(t.Context())
	if !errors.Is(err, ErrInvalidPreparedRecoveryEvidence) ||
		!strings.Contains(err.Error(), corrupt.prepared.WithdrawalID.String()) {
		t.Fatalf("recovery = %v, want the contradictory payout named", err)
	}
	assertRecoveryInitialState(t, corrupt)
	assertRecoveryDurableState(t, other, "two-network-recoverer", false)
	var got string
	if err := corrupt.db.Raw(`SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		unsignedID).Scan(&got).Error; err != nil || got != "queued/1" {
		t.Fatalf("the unsigned claim behind it is %s, %v, want requeued", got, err)
	}
}

// Recovery alone compares what an intent signed with the nonce and address allocated to it: the database does not.
func TestASignatureAtAnotherNonceThanItsAllocationIsNoRecoveryEvidence(t *testing.T) {
	t.Parallel()
	signed, err := BuildSignedTransaction(testWallet(t, strings.Repeat("1", 64)), Request{
		ChainID: big.NewInt(1), Nonce: 7, Destination: testDestination, AmountAtomic: big.NewInt(1), GasLimit: 21_000,
		LegacyFee: &LegacyFee{GasPrice: big.NewInt(1)},
	})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := json.Marshal(signed.ProtocolIdentity())
	if err != nil {
		t.Fatal(err)
	}
	digest := signed.SHA256()
	candidate := recoveryCandidate{IntentIdentity: string(identity), IntentTxHash: signed.TxHash(),
		IntentBytes: signed.WireBytes(), IntentDigest: digest[:]}
	from := signed.ProtocolIdentity().From
	for name, allocated := range map[string]struct {
		nonce, address string
		valid          bool
	}{
		"its own":         {"7", from, true},
		"another nonce":   {"8", from, false},
		"another address": {"7", strings.ToLower(testDestination), false},
	} {
		if valid := recoveryCryptographicEvidenceValid(candidate,
			recoveryAllocation{Nonce: allocated.nonce, Address: allocated.address}); valid != allocated.valid {
			t.Errorf("%s: valid = %t, want %t", name, valid, allocated.valid)
		}
	}
}

func seedRecoveryPreparedFixture(t *testing.T, leaseDuration time.Duration) recoveryPreparedFixture {
	t.Helper()
	return prepareRecoveryFixture(t, seedPreparationFixture(t), leaseDuration)
}

func prepareRecoveryFixture(
	t *testing.T, fixture preparationFixture, leaseDuration time.Duration,
) recoveryPreparedFixture {
	t.Helper()
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "2")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, leaseDuration)
	seedNonceCursor(t, fixture, 7)
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), execution.Lease, testWallet(t, strings.Repeat("1", 64)),
		SignedAttemptEstimate{
			ObservedPendingNonce: 7,
			GasLimit:             65_000, MaxPriorityFeePerGas: big.NewInt(1_000_000_000),
			MaxFeePerGas: big.NewInt(3_000_000_000), ProviderID: preparationProviderID,
		},
	)
	if err != nil {
		t.Fatalf("prepare recovery fixture: %v", err)
	}
	return recoveryPreparedFixture{preparationFixture: fixture, execution: execution, prepared: prepared}
}

// Lapses every lease the wait would have, both ends moved back past the fence that refuses backdating one.
func waitForRecoveryLeaseExpiry(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) {
	t.Helper()
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE withdrawals
			   SET lease_acquired_at = lease_acquired_at - (lease_expires_at - clock_timestamp())
			                           - interval '50 milliseconds',
			       lease_expires_at = clock_timestamp() - interval '50 milliseconds'
			 WHERE lease_expires_at > clock_timestamp()
			   AND lease_expires_at <= (SELECT lease_expires_at FROM withdrawals WHERE id = ?)`, withdrawalID)
	})
}

// Really waits: for a test whose other session holds the payout's row, which ALTER TABLE would wait behind.
func sleepOutRecoveryLease(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) {
	t.Helper()
	if err := db.Exec(`
		SELECT pg_sleep(
			GREATEST(EXTRACT(EPOCH FROM lease_expires_at - clock_timestamp()) + 0.05, 0)::double precision
		)
		FROM withdrawals WHERE id = ?
	`, withdrawalID).Error; err != nil {
		t.Fatalf("wait for recovery lease expiry: %v", err)
	}
}

func assertRecoveryInitialState(t *testing.T, fixture recoveryPreparedFixture) {
	t.Helper()
	var snapshot struct {
		AttemptStatus    string `gorm:"column:attempt_status"`
		AllocationStatus string `gorm:"column:allocation_status"`
		WithdrawalStatus string `gorm:"column:withdrawal_status"`
		CaseCount        int64  `gorm:"column:case_count"`
		ActiveHolds      int64  `gorm:"column:active_holds"`
	}
	if err := fixture.db.Raw(`
		SELECT attempt.status AS attempt_status,
		       allocation.status AS allocation_status,
		       withdrawal.status AS withdrawal_status,
		       (SELECT count(*) FROM outbound_reconciliation_cases
		         WHERE withdrawal_id = withdrawal.id) AS case_count,
		       (SELECT count(*) FROM withdrawal_reservations
		         WHERE withdrawal_id = withdrawal.id AND status = 'active') AS active_holds
		  FROM outbound_broadcast_attempts AS attempt
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = attempt.signed_transaction_intent_id
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_nonce_allocation_id
		  JOIN withdrawals AS withdrawal ON withdrawal.id = attempt.withdrawal_id
		 WHERE attempt.id = ?
	`, fixture.prepared.BroadcastAttemptID).Scan(&snapshot).Error; err != nil {
		t.Fatalf("load initial recovery state: %v", err)
	}
	if snapshot.AttemptStatus != "started" || snapshot.AllocationStatus != "signed" ||
		snapshot.WithdrawalStatus != "signing" || snapshot.CaseCount != 0 || snapshot.ActiveHolds != 2 {
		t.Fatalf("initial recovery state = %+v", snapshot)
	}
}

func assertRecoveryDurableState(
	t *testing.T,
	fixture recoveryPreparedFixture,
	recoveredBy string,
	operatorAttention bool,
) {
	t.Helper()
	var snapshot struct {
		AttemptStatus      string     `gorm:"column:attempt_status"`
		AttemptSafeCode    *string    `gorm:"column:attempt_safe_code"`
		AttemptContextOK   bool       `gorm:"column:attempt_context_ok"`
		AttemptCompletedAt *time.Time `gorm:"column:attempt_completed_at"`
		AllocationStatus   string     `gorm:"column:allocation_status"`
		WithdrawalStatus   string     `gorm:"column:withdrawal_status"`
		WithdrawalOwner    *string    `gorm:"column:withdrawal_owner"`
		ActiveHolds        int64      `gorm:"column:active_holds"`
		CaseCount          int64      `gorm:"column:case_count"`
	}
	attemptContext := recoveryExpiredAttemptContext
	if operatorAttention {
		attemptContext = recoveryInvalidAttemptContext
	}
	if err := fixture.db.Raw(`
		SELECT attempt.status AS attempt_status,
		       attempt.safe_error_code AS attempt_safe_code,
		       attempt.safe_context = ?::jsonb AS attempt_context_ok,
		       attempt.completed_at AS attempt_completed_at,
		       allocation.status AS allocation_status,
		       withdrawal.status AS withdrawal_status,
		       withdrawal.lease_owner AS withdrawal_owner,
		       (SELECT count(*) FROM withdrawal_reservations
		         WHERE withdrawal_id = withdrawal.id AND status = 'active') AS active_holds,
		       (SELECT count(*) FROM outbound_reconciliation_cases
		         WHERE withdrawal_id = withdrawal.id) AS case_count
		  FROM outbound_broadcast_attempts AS attempt
		  JOIN signed_transaction_intents AS intent
		    ON intent.id = attempt.signed_transaction_intent_id
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_nonce_allocation_id
		  JOIN withdrawals AS withdrawal ON withdrawal.id = attempt.withdrawal_id
		 WHERE attempt.id = ?
	`, attemptContext, fixture.prepared.BroadcastAttemptID).Scan(&snapshot).Error; err != nil {
		t.Fatalf("load durable recovery state: %v", err)
	}
	wantCode := recoveryExpiredSafeCode
	if operatorAttention {
		wantCode = recoveryInvalidSafeCode
	}
	if snapshot.AttemptStatus != "ambiguous" || snapshot.AttemptSafeCode == nil ||
		*snapshot.AttemptSafeCode != wantCode || !snapshot.AttemptContextOK ||
		snapshot.AttemptCompletedAt == nil || snapshot.AllocationStatus != "reconciliation_required" ||
		snapshot.WithdrawalStatus != "signing" || snapshot.WithdrawalOwner == nil ||
		*snapshot.WithdrawalOwner != fixture.execution.Lease.Owner ||
		snapshot.ActiveHolds != 2 || snapshot.CaseCount != 1 {
		t.Fatalf("durable recovery state = %+v", snapshot)
	}

	var reconciliation OutboundReconciliationCase
	if err := fixture.db.First(
		&reconciliation, "broadcast_attempt_id = ?", fixture.prepared.BroadcastAttemptID,
	).Error; err != nil {
		t.Fatalf("load recovery reconciliation case: %v", err)
	}
	wantStatus := OutboundReconciliationStatusPending
	wantReason, wantContext := "crash_after_prepare", recoveryExpiredCaseContext
	if operatorAttention {
		wantStatus = OutboundReconciliationStatusOperatorAttention
		wantReason, wantContext = "invalid_prepared_evidence", recoveryInvalidCaseContext
	}
	expectedID := uuid.NewSHA1(
		uuid.NameSpaceOID,
		[]byte("fiatless:evm:reconciliation:"+fixture.prepared.BroadcastAttemptID.String()),
	)
	if reconciliation.ID != expectedID || reconciliation.Status != wantStatus ||
		reconciliation.ReasonCode != wantReason || reconciliation.CreatedBy != recoveredBy ||
		reconciliation.LastSafeErrorCode == nil || *reconciliation.LastSafeErrorCode != wantCode ||
		!jsonEqualRecoveryTest(reconciliation.SafeContext, []byte(wantContext)) ||
		(operatorAttention && (reconciliation.AttentionReasonCode == nil ||
			*reconciliation.AttentionReasonCode != "invalid_prepared_evidence" ||
			reconciliation.AttentionRequestedAt == nil)) {
		t.Fatalf("recovery reconciliation case = %+v", reconciliation)
	}

	var wire, digest []byte
	if err := fixture.db.Raw(`
		SELECT signed_transaction_bytes, signed_transaction_sha256
		  FROM signed_transaction_intents WHERE id = ?
	`, fixture.prepared.SignedTransactionIntentID).Row().Scan(&wire, &digest); err != nil {
		t.Fatalf("load preserved signed evidence: %v", err)
	}
	if !operatorAttention && (!bytes.Equal(wire, fixture.prepared.SignedTransactionBytes()) ||
		!bytes.Equal(digest, fixture.prepared.SignedTransactionSHA256[:])) {
		t.Fatal("recovery changed immutable signed evidence")
	}
}

func assertRecoveryCaseCount(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, want int64) {
	t.Helper()
	var count int64
	if err := db.Model(&OutboundReconciliationCase{}).
		Where("withdrawal_id = ?", withdrawalID).Count(&count).Error; err != nil {
		t.Fatalf("count recovery cases: %v", err)
	}
	if count != want {
		t.Fatalf("recovery case count = %d, want %d", count, want)
	}
}

func setRecoveryTrigger(t *testing.T, db *gorm.DB, trigger string, enabled bool) {
	t.Helper()
	state := "DISABLE"
	if enabled {
		state = "ENABLE"
	}
	if err := db.Exec("ALTER TABLE " + recoveryTriggerTable(trigger) + " " + state + " TRIGGER " + trigger).Error; err != nil {
		t.Fatalf("%s recovery fixture trigger %s: %v", strings.ToLower(state), trigger, err)
	}
}

func recoveryTriggerTable(trigger string) string {
	if trigger == "signed_transaction_intents_immutable" {
		return "signed_transaction_intents"
	}
	return "outbound_broadcast_attempts"
}

func jsonEqualRecoveryTest(left, right []byte) bool {
	var leftValue, rightValue any
	return json.Unmarshal(left, &leftValue) == nil && json.Unmarshal(right, &rightValue) == nil &&
		reflect.DeepEqual(leftValue, rightValue)
}
