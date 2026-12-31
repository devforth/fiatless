package evmoutbound

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

type reconciliationFixture struct {
	preparationFixture
	prepared PreparedSignedAttempt
	caseID   uuid.UUID
}

func seedPreparedReconciliationBase(t *testing.T) (preparationFixture, PreparedSignedAttempt) {
	t.Helper()
	fixture := seedPreparationFixture(t)
	return fixture, prepareReconciliationPayout(t, fixture)
}

// A payout of the token signed at nonce 7, not sent yet.
func prepareReconciliationPayout(t *testing.T, fixture preparationFixture) PreparedSignedAttempt {
	t.Helper()
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 3*time.Minute)
	seedNonceCursor(t, fixture, 7)
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), execution.Lease, testWallet(t, strings.Repeat("1", 64)),
		SignedAttemptEstimate{
			ObservedPendingNonce: 7, GasLimit: 65_000,
			MaxPriorityFeePerGas: big.NewInt(1_000_000_000),
			MaxFeePerGas:         big.NewInt(2_000_000_000),
			ProviderID:           preparationProviderID,
		},
	)
	if err != nil {
		t.Fatalf("prepare reconciliation fixture: %v", err)
	}
	return prepared
}

func seedReconciliationFixture(t *testing.T) reconciliationFixture {
	t.Helper()
	fixture, prepared := seedPreparedReconciliationBase(t)
	if err := fixture.store.MarkBroadcastAmbiguous(
		t.Context(), prepared, "provider_timeout_outcome_unknown",
	); err != nil {
		t.Fatalf("create ambiguous reconciliation fixture: %v", err)
	}
	var row struct {
		CaseID uuid.UUID `gorm:"column:case_id"`
	}
	if err := fixture.db.Raw(`
		SELECT id AS case_id
		  FROM outbound_reconciliation_cases
		 WHERE signed_transaction_intent_id = ?
	`, prepared.SignedTransactionIntentID).Scan(&row).Error; err != nil {
		t.Fatalf("load reconciliation case ID: %v", err)
	}
	if row.CaseID == uuid.Nil {
		t.Fatal("ambiguous transition created no reconciliation case")
	}
	return reconciliationFixture{preparationFixture: fixture, prepared: prepared, caseID: row.CaseID}
}

func TestStoreClaimReconciliationConcurrentSingleOwnerAndDefensiveEvidence(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	before := databaseTime(t, fixture.db)
	start := make(chan struct{})
	type claimResult struct {
		lease ReconciliationLease
		err   error
	}
	results := make(chan claimResult, 2)
	var workers sync.WaitGroup
	for _, owner := range []string{"reconciler-a", "reconciler-b"} {
		workers.Go(func() {
			<-start
			lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), owner, 45*time.Second)
			results <- claimResult{lease: lease, err: err}
		})
	}
	close(start)
	workers.Wait()
	close(results)
	after := databaseTime(t, fixture.db)

	var claimed ReconciliationLease
	noWork := 0
	for result := range results {
		switch {
		case result.err == nil:
			if claimed.CaseID != uuid.Nil {
				t.Fatal("two workers claimed one reconciliation case")
			}
			claimed = result.lease
		case errors.Is(result.err, ErrNoReconciliationWork):
			noWork++
		default:
			t.Fatalf("claim reconciliation: %v", result.err)
		}
	}
	if claimed.CaseID != fixture.caseID || noWork != 1 || claimed.FencingToken != 1 ||
		claimed.AttemptCount != 1 || claimed.MaxAttempts != 20 ||
		claimed.BlockchainID != fixture.blockchainID ||
		claimed.WithdrawalID != fixture.prepared.WithdrawalID ||
		claimed.SignedTransactionIntentID != fixture.prepared.SignedTransactionIntentID ||
		claimed.OriginalBroadcastAttemptID != fixture.prepared.BroadcastAttemptID ||
		claimed.WithdrawalFencingToken != 1 || claimed.TxHash != fixture.prepared.TxHash ||
		claimed.ProviderID != preparationProviderID {
		t.Fatalf("claimed reconciliation identity = %s", claimed)
	}
	if claimed.AcquiredAt.Before(before) || claimed.ExpiresAt.After(after.Add(45*time.Second)) ||
		claimed.ExpiresAt.Sub(claimed.AcquiredAt) != 45*time.Second {
		t.Fatalf("database reconciliation lease times acquired=%s expires=%s bounds=[%s,%s]",
			claimed.AcquiredAt, claimed.ExpiresAt, before, after)
	}
	originalWire := fixture.prepared.SignedTransactionBytes()
	if !bytes.Equal(claimed.SignedTransactionBytes(), originalWire) {
		t.Fatal("reconciliation did not load exact immutable signed bytes")
	}
	wire := claimed.SignedTransactionBytes()
	wire[0] ^= 0xff
	if bytes.Equal(wire, claimed.SignedTransactionBytes()) || bytes.Equal(wire, originalWire) {
		t.Fatal("reconciliation signed bytes alias mutable caller storage")
	}
	for _, formatted := range []string{fmt.Sprintf("%+v", claimed), fmt.Sprintf("%#v", claimed)} {
		if !strings.Contains(formatted, "[REDACTED]") || strings.Contains(formatted, string(originalWire)) {
			t.Fatalf("reconciliation lease formatting exposed bytes: %s", formatted)
		}
	}

	var state struct {
		Status       string
		Owner        *string    `gorm:"column:lease_owner"`
		Fence        int64      `gorm:"column:lease_fencing_token"`
		AttemptCount int        `gorm:"column:attempt_count"`
		AcquiredAt   *time.Time `gorm:"column:lease_acquired_at"`
		ExpiresAt    *time.Time `gorm:"column:lease_expires_at"`
	}
	if err := fixture.db.Raw(`
		SELECT status, lease_owner, lease_fencing_token, attempt_count,
		       lease_acquired_at, lease_expires_at
		  FROM outbound_reconciliation_cases WHERE id = ?
	`, fixture.caseID).Scan(&state).Error; err != nil {
		t.Fatalf("load claimed reconciliation state: %v", err)
	}
	if state.Status != "running" || state.Owner == nil || *state.Owner != claimed.Owner ||
		state.Fence != claimed.FencingToken || state.AttemptCount != 1 ||
		state.AcquiredAt == nil || !state.AcquiredAt.Equal(claimed.AcquiredAt) ||
		state.ExpiresAt == nil || !state.ExpiresAt.Equal(claimed.ExpiresAt) {
		t.Fatalf("persisted reconciliation lease = %+v", state)
	}
}

func TestStoreRenewReconciliationReloadsAuthorityAndRejectsStaleFence(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "renew-reconciler", 30*time.Second)
	if err != nil {
		t.Fatalf("claim renewal fixture: %v", err)
	}
	tampered := lease
	tampered.TxHash = "0x" + strings.Repeat("f", 64)
	tampered.ProviderID = "https://user:secret@rpc.invalid"
	tampered.signedTransactionBytes = []byte("secret-mutated-copy")
	renewed, err := fixture.store.RenewReconciliation(t.Context(), tampered, 2*time.Minute)
	if err != nil {
		t.Fatalf("renew reconciliation: %v", err)
	}
	if !renewed.ExpiresAt.After(lease.ExpiresAt) || renewed.FencingToken != lease.FencingToken ||
		renewed.TxHash != fixture.prepared.TxHash || renewed.ProviderID != preparationProviderID ||
		!bytes.Equal(renewed.SignedTransactionBytes(), fixture.prepared.SignedTransactionBytes()) {
		t.Fatalf("renewed reconciliation did not reload authority: %s", renewed)
	}
	stale := renewed
	stale.FencingToken++
	if _, err := fixture.store.RenewReconciliation(t.Context(), stale, time.Minute); !errors.Is(err, ErrReconciliationLeaseLost) {
		t.Fatalf("stale reconciliation renewal error = %v, want ErrReconciliationLeaseLost", err)
	}
}

func TestStoreRetryReconciliationIsFencedDelayedAndIdempotent(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "retry-reconciler", time.Minute)
	if err != nil {
		t.Fatalf("claim retry fixture: %v", err)
	}
	const safeCode = "provider_still_unavailable"
	// An hour: with a sub-second delay the wall clock between statements decides the outcome.
	const retryDelay = time.Hour
	if err := fixture.store.RetryReconciliation(t.Context(), lease, retryDelay, safeCode); err != nil {
		t.Fatalf("schedule reconciliation retry: %v", err)
	}
	if err := fixture.store.RetryReconciliation(t.Context(), lease, retryDelay, safeCode); err != nil {
		t.Fatalf("idempotent reconciliation retry: %v", err)
	}
	var retryState struct {
		Status        string
		Owner         *string    `gorm:"column:lease_owner"`
		NextAttemptAt *time.Time `gorm:"column:next_attempt_at"`
		SafeCode      *string    `gorm:"column:last_safe_error_code"`
		LastErrorAt   *time.Time `gorm:"column:last_error_at"`
	}
	if err := fixture.db.Raw(`
		SELECT status, lease_owner, next_attempt_at,
		       last_safe_error_code, last_error_at
		  FROM outbound_reconciliation_cases WHERE id = ?
	`, fixture.caseID).Scan(&retryState).Error; err != nil {
		t.Fatalf("load retry state: %v", err)
	}
	if retryState.Status != "retry" || retryState.Owner != nil || retryState.NextAttemptAt == nil ||
		retryState.SafeCode == nil || *retryState.SafeCode != safeCode || retryState.LastErrorAt == nil {
		t.Fatalf("persisted retry state = %+v", retryState)
	}
	if _, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "early-reconciler", time.Minute); !errors.Is(err, ErrNoReconciliationWork) {
		t.Fatalf("early retry claim error = %v, want ErrNoReconciliationWork", err)
	}
	result := fixture.db.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET next_attempt_at = clock_timestamp() - INTERVAL '1 second'
		 WHERE id = ? AND next_attempt_at > clock_timestamp()
	`, fixture.caseID)
	if result.Error != nil {
		t.Fatalf("elapse the retry delay: %v", result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("the retry delay was already elapsed, so the claim below proves nothing")
	}
	second, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "second-reconciler", time.Minute)
	if err != nil {
		t.Fatalf("claim delayed retry: %v", err)
	}
	if second.FencingToken != lease.FencingToken+1 || second.AttemptCount != lease.AttemptCount+1 {
		t.Fatalf("reclaimed retry lease = %s, first = %s", second, lease)
	}
	if err := fixture.store.RetryReconciliation(t.Context(), lease, 0, safeCode); !errors.Is(err, ErrReconciliationLeaseLost) {
		t.Fatalf("stale retry error = %v, want ErrReconciliationLeaseLost", err)
	}
}

func TestStoreClaimReconciliationRecoversExpiredRunningLeaseAtomically(t *testing.T) {
	fixture := seedReconciliationFixture(t)
	// Two seconds: a shorter lease can expire inside the claim's own round trip on a loaded runner.
	first, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "expired-reconciler", 2*time.Second)
	if err != nil {
		t.Fatalf("claim expiring reconciliation: %v", err)
	}
	if err := fixture.db.Exec("SELECT pg_sleep(2.1)").Error; err != nil {
		t.Fatalf("expire reconciliation lease by database time: %v", err)
	}
	second, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "replacement-reconciler", time.Minute)
	if err != nil {
		t.Fatalf("reclaim expired reconciliation: %v", err)
	}
	if second.CaseID != first.CaseID || second.FencingToken != first.FencingToken+1 ||
		second.AttemptCount != first.AttemptCount+1 || second.Owner != "replacement-reconciler" ||
		!bytes.Equal(second.SignedTransactionBytes(), first.SignedTransactionBytes()) {
		t.Fatalf("replacement reconciliation lease = %s, first = %s", second, first)
	}
	var safeCode *string
	if err := fixture.db.Raw(`
		SELECT last_safe_error_code FROM outbound_reconciliation_cases WHERE id = ?
	`, fixture.caseID).Scan(&safeCode).Error; err != nil {
		t.Fatalf("load expired-lease classification: %v", err)
	}
	if safeCode == nil || *safeCode != reconciliationLeaseExpiredCode {
		t.Fatalf("expired lease safe code = %v", safeCode)
	}
	if _, err := fixture.store.RenewReconciliation(t.Context(), first, time.Minute); !errors.Is(err, ErrReconciliationLeaseLost) {
		t.Fatalf("expired owner renewal error = %v, want ErrReconciliationLeaseLost", err)
	}
	if err := fixture.store.RetryReconciliation(t.Context(), first, 0, "old_worker_retry"); !errors.Is(err, ErrReconciliationLeaseLost) {
		t.Fatalf("expired owner retry error = %v, want ErrReconciliationLeaseLost", err)
	}
}

func TestStoreRetryReconciliationEscalatesAtMaxAttemptsAndKeepsEvidence(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	originalWire := fixture.prepared.SignedTransactionBytes()
	var finalLease ReconciliationLease
	for {
		lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "max-reconciler", time.Minute)
		if err != nil {
			t.Fatalf("claim reconciliation attempt before max: %v", err)
		}
		if lease.AttemptCount == lease.MaxAttempts {
			finalLease = lease
			break
		}
		if err := fixture.store.RetryReconciliation(t.Context(), lease, 0, "outcome_still_unknown"); err != nil {
			t.Fatalf("retry reconciliation attempt %d: %v", lease.AttemptCount, err)
		}
	}
	if err := fixture.store.RetryReconciliation(t.Context(), finalLease, 0, "attempt_budget_exhausted"); err != nil {
		t.Fatalf("escalate max reconciliation attempt: %v", err)
	}
	if err := fixture.store.RetryReconciliation(t.Context(), finalLease, 0, "attempt_budget_exhausted"); err != nil {
		t.Fatalf("idempotent max-attempt escalation: %v", err)
	}
	var state struct {
		Status             string
		Owner              *string    `gorm:"column:lease_owner"`
		NextAttemptAt      *time.Time `gorm:"column:next_attempt_at"`
		AttemptCount       int        `gorm:"column:attempt_count"`
		AttentionReason    *string    `gorm:"column:attention_reason_code"`
		AttentionRequested *time.Time `gorm:"column:attention_requested_at"`
		SafeCode           *string    `gorm:"column:last_safe_error_code"`
	}
	if err := fixture.db.Raw(`
		SELECT status, lease_owner, next_attempt_at, attempt_count,
		       attention_reason_code, attention_requested_at, last_safe_error_code
		  FROM outbound_reconciliation_cases WHERE id = ?
	`, fixture.caseID).Scan(&state).Error; err != nil {
		t.Fatalf("load operator-attention state: %v", err)
	}
	if state.Status != "operator_attention" || state.Owner != nil || state.NextAttemptAt != nil ||
		state.AttemptCount != finalLease.MaxAttempts || state.AttentionReason == nil ||
		*state.AttentionReason != reconciliationExhaustedCode || state.AttentionRequested == nil ||
		state.SafeCode == nil || *state.SafeCode != "attempt_budget_exhausted" {
		t.Fatalf("operator-attention state = %+v", state)
	}
	assertReconciliationEvidenceAndHoldsUnchanged(t, fixture, originalWire)
	if _, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "post-attention", time.Minute); !errors.Is(err, ErrNoReconciliationWork) {
		t.Fatalf("post-attention claim error = %v, want ErrNoReconciliationWork", err)
	}
}

func TestStoreClaimReconciliationEscalatesMalformedImmutableEvidence(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedPreparedReconciliationBase(t)
	originalWire := prepared.SignedTransactionBytes()
	now := databaseTime(t, fixture.db)
	row := testutil.OutboundReconciliationCase{
		ID: uuid.New(), BlockchainID: fixture.blockchainID,
		WithdrawalID:              prepared.WithdrawalID,
		SignedTransactionIntentID: prepared.SignedTransactionIntentID,
		Generation:                1, ReasonCode: "malformed_test_fixture",
		Status:      testutil.OutboundReconciliationStatusPending,
		MaxAttempts: 20, NextAttemptAt: &now,
		SafeContext: datatypes.JSON([]byte(`{"redacted":true}`)),
		CreatedBy:   "malformed-reconciler", CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, fixture.db, &row)

	_, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "evidence-reconciler", time.Minute)
	if !errors.Is(err, ErrReconciliationEscalated) {
		t.Fatalf("malformed evidence claim error = %v, want ErrReconciliationEscalated", err)
	}
	var state struct {
		Status             string
		AttentionReason    *string    `gorm:"column:attention_reason_code"`
		AttentionRequested *time.Time `gorm:"column:attention_requested_at"`
		SafeCode           *string    `gorm:"column:last_safe_error_code"`
	}
	if err := fixture.db.Raw(`
		SELECT status, attention_reason_code, attention_requested_at,
		       last_safe_error_code
		  FROM outbound_reconciliation_cases WHERE id = ?
	`, row.ID).Scan(&state).Error; err != nil {
		t.Fatalf("load malformed-evidence escalation: %v", err)
	}
	if state.Status != "operator_attention" || state.AttentionReason == nil ||
		*state.AttentionReason != reconciliationInvalidCode || state.AttentionRequested == nil ||
		state.SafeCode == nil || *state.SafeCode != reconciliationInvalidCode {
		t.Fatalf("malformed evidence escalation = %+v", state)
	}
	wrapped := reconciliationFixture{preparationFixture: fixture, prepared: prepared, caseID: row.ID}
	assertReconciliationEvidenceAndHoldsUnchanged(t, wrapped, originalWire)
}

func TestStoreReconciliationValidationDoesNotEchoCredentials(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	unsafeOwner := "https://user:password@rpc.invalid"
	_, err := fixture.store.claimReconciliationAllNetworks(t.Context(), unsafeOwner, time.Minute)
	if !errors.Is(err, ErrInvalidReconciliationWork) || strings.Contains(err.Error(), unsafeOwner) {
		t.Fatalf("unsafe owner error = %v", err)
	}
	if _, err := fixture.store.claimReconciliationAllNetworks(
		t.Context(), "bounded-reconciler", maxReconciliationLeaseDuration+time.Microsecond,
	); !errors.Is(err, ErrInvalidReconciliationWork) {
		t.Fatalf("oversized lease error = %v, want ErrInvalidReconciliationWork", err)
	}
	lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "safe-reconciler", time.Minute)
	if err != nil {
		t.Fatalf("claim validation fixture: %v", err)
	}
	unsafeCode := "https://user:password@rpc.invalid/private"
	err = fixture.store.RetryReconciliation(t.Context(), lease, 0, unsafeCode)
	if !errors.Is(err, ErrInvalidReconciliationWork) || strings.Contains(err.Error(), unsafeCode) {
		t.Fatalf("unsafe retry classification error = %v", err)
	}
	for _, delay := range []time.Duration{time.Nanosecond, maxReconciliationRetryDelay + time.Microsecond} {
		if err := fixture.store.RetryReconciliation(t.Context(), lease, delay, "bounded_retry"); !errors.Is(err, ErrInvalidReconciliationWork) {
			t.Fatalf("invalid retry delay %s error = %v", delay, err)
		}
	}
	var status string
	if err := fixture.db.Raw(`
		SELECT status FROM outbound_reconciliation_cases WHERE id = ?
	`, fixture.caseID).Scan(&status).Error; err != nil {
		t.Fatalf("reload validation fixture: %v", err)
	}
	if status != "running" {
		t.Fatalf("unsafe validation mutated reconciliation status to %q", status)
	}
}

func TestStoreClaimReconciliationForNetworksIsFailClosed(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	for _, networkIDs := range [][]uuid.UUID{nil, {}, {uuid.Nil}} {
		if _, err := fixture.store.ClaimReconciliationForNetworks(
			t.Context(), "scoped-reconciler", time.Minute, networkIDs,
		); !errors.Is(err, ErrInvalidReconciliationWork) {
			t.Fatalf("allowlist %v error = %v, want ErrInvalidReconciliationWork", networkIDs, err)
		}
	}

	unwired := uuid.New()
	if _, err := fixture.store.ClaimReconciliationForNetworks(
		t.Context(), "scoped-reconciler", time.Minute, []uuid.UUID{unwired},
	); !errors.Is(err, ErrNoReconciliationWork) {
		t.Fatalf("unwired network claim error = %v, want ErrNoReconciliationWork", err)
	}

	lease, err := fixture.store.ClaimReconciliationForNetworks(
		t.Context(), "scoped-reconciler", time.Minute,
		[]uuid.UUID{fixture.blockchainID, fixture.blockchainID},
	)
	if err != nil {
		t.Fatalf("claim configured network: %v", err)
	}
	if lease.CaseID != fixture.caseID || lease.BlockchainID != fixture.blockchainID {
		t.Fatalf("scoped reconciliation lease = %s", lease)
	}
}

func assertReconciliationEvidenceAndHoldsUnchanged(
	t *testing.T,
	fixture reconciliationFixture,
	originalWire []byte,
) {
	t.Helper()
	var intent struct {
		SignedTransactionBytes []byte `gorm:"column:signed_transaction_bytes"`
	}
	if err := fixture.db.Raw(`
		SELECT signed_transaction_bytes FROM signed_transaction_intents WHERE id = ?
	`, fixture.prepared.SignedTransactionIntentID).Scan(&intent).Error; err != nil {
		t.Fatalf("load immutable signed bytes after attention: %v", err)
	}
	if !bytes.Equal(intent.SignedTransactionBytes, originalWire) {
		t.Fatal("operator attention changed immutable signed bytes")
	}
	var activeHolds int64
	if err := fixture.db.Model(&testutil.WithdrawalReservation{}).
		Where("withdrawal_id = ? AND status = 'active'", fixture.prepared.WithdrawalID).
		Count(&activeHolds).Error; err != nil {
		t.Fatalf("count active holds after attention: %v", err)
	}
	if activeHolds != 2 {
		t.Fatalf("active holds after attention = %d, want 2", activeHolds)
	}
}

// A reconciliation case is claimed only while its network's scanner is healthy, as a payout is.
func TestAReconciliationWaitsForAHealthyScanner(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	testutil.SetCheckpoint(t, fixture.db, fixture.blockchainID, "live:evm:canonical:v1", "scanner_stale = true")
	if _, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "scanner-wait", time.Minute); !errors.Is(err,
		ErrNoReconciliationWork) {
		t.Fatalf("a reconciliation under a stale scanner = %v, want it left unclaimed", err)
	}
	testutil.SetCheckpoint(t, fixture.db, fixture.blockchainID, "live:evm:canonical:v1", "scanner_stale = false")
	lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "scanner-wait", time.Minute)
	if err != nil || lease.CaseID != fixture.caseID {
		t.Fatalf("the reconciliation once its scanner is healthy = %+v, %v", lease, err)
	}
}
