package repositories_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/evmsweep"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const reconciliationWorker = "reconciliation-worker-1"

// driveSweepToReconciliation prepares one exact native transfer and drives its
// initial broadcast to an ambiguous provider outcome, leaving exactly one
// pending reconciliation case over immutable signed evidence.
func driveSweepToReconciliation(
	t *testing.T,
) (preparedFixture, evmsweep.PreparedSweepAttempt) {
	t.Helper()
	fixture := newPreparedNativeFixture(t)
	// Prepare above nonce zero so a "behind" observation stays a real drift
	// instead of wrapping around uint64.
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 1),
	)
	if err != nil {
		t.Fatalf("prepare signed attempt: %v", err)
	}
	err = fixture.store.BroadcastInitial(
		t.Context(), *prepared, 30*time.Second, time.Second,
		func(context.Context, []byte) (string, error) {
			return "", errors.New("rpc timeout")
		},
	)
	if !errors.Is(err, evmsweep.ErrInitialBroadcastAmbiguous) {
		t.Fatalf("drive initial broadcast to reconciliation: %v", err)
	}
	return fixture, *prepared
}

func claimSweepReconciliationLease(
	t *testing.T,
	fixture preparedFixture,
) evmsweep.SweepReconciliationLease {
	t.Helper()
	lease, err := fixture.store.ClaimSweepReconciliation(
		t.Context(), reconciliationWorker, time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("claim sweep reconciliation: %v", err)
	}
	if lease == nil {
		t.Fatal("claim sweep reconciliation returned no lease")
	}
	return *lease
}

type sweepReconciliationSnapshot struct {
	Execution    string  `gorm:"column:execution_status"`
	Allocation   string  `gorm:"column:allocation_status"`
	RootAttempt  string  `gorm:"column:root_status"`
	CaseStatus   string  `gorm:"column:case_status"`
	Resolution   *string `gorm:"column:resolution_code"`
	Attention    *string `gorm:"column:attention_reason_code"`
	LastSafeCode *string `gorm:"column:last_safe_error_code"`
	Attempts     int64   `gorm:"column:attempt_count"`
}

func sweepReconciliationState(
	t *testing.T,
	db *gorm.DB,
	prepared evmsweep.PreparedSweepAttempt,
) sweepReconciliationSnapshot {
	t.Helper()
	var snapshot sweepReconciliationSnapshot
	if err := db.Raw(`
		SELECT execution.status AS execution_status,
		       allocation.status AS allocation_status,
		       root_attempt.status AS root_status,
		       reconciliation.status AS case_status,
		       reconciliation.resolution_code,
		       reconciliation.attention_reason_code,
		       reconciliation.last_safe_error_code,
		       (
		           SELECT count(*)
		             FROM evm_sweep_broadcast_attempts AS every
		            WHERE every.signed_transaction_intent_id = intent.id
		       ) AS attempt_count
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_signed_transaction_intents AS intent
		    ON intent.evm_sweep_leg_execution_id = execution.id
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.id = intent.evm_sweep_nonce_allocation_id
		  JOIN evm_sweep_broadcast_attempts AS root_attempt
		    ON root_attempt.signed_transaction_intent_id = intent.id
		   AND root_attempt.reconciliation_case_id IS NULL
		  JOIN evm_sweep_reconciliation_cases AS reconciliation
		    ON reconciliation.signed_transaction_intent_id = intent.id
		 WHERE execution.id = ?
	`, prepared.ExecutionID).Scan(&snapshot).Error; err != nil {
		t.Fatalf("read sweep reconciliation state: %v", err)
	}
	return snapshot
}

// TestSweepReconciliationObservedExactResolvesWithoutSend proves the exact
// persisted transaction found on chain returns to the broadcast lifecycle with
// no send and no second attempt.
func TestSweepReconciliationObservedExactResolvesWithoutSend(t *testing.T) {
	fixture, prepared := driveSweepToReconciliation(t)
	lease := claimSweepReconciliationLease(t, fixture)

	observation, err := evmsweep.NewFoundSweepReconciliationObservation(
		preparationProviderID, prepared.TxHash, prepared.SignedTransactionBytes(),
	)
	if err != nil {
		t.Fatalf("build found observation: %v", err)
	}
	outcome, authorization, err := fixture.store.ApplySweepReconciliationObservation(
		t.Context(), lease, observation, time.Second,
	)
	if err != nil {
		t.Fatalf("apply exact observation: %v", err)
	}
	if authorization != nil {
		t.Fatal("an exact observed transaction must never authorize a send")
	}
	if outcome.Kind != evmsweep.SweepReconciliationResolvedNoSend {
		t.Fatalf("outcome kind = %s, want resolved_no_send", outcome.Kind)
	}

	state := sweepReconciliationState(t, fixture.db, prepared)
	if state.Execution != "broadcast" || state.Allocation != "broadcast" ||
		state.CaseStatus != "resolved" || state.RootAttempt != "ambiguous" ||
		state.Attempts != 1 {
		t.Fatalf("resolved state = %+v", state)
	}
	if state.Resolution == nil || *state.Resolution != "observed_exact_transaction" {
		t.Fatalf("resolution code = %v, want observed_exact_transaction", state.Resolution)
	}
}

// TestSweepReconciliationObservedMismatchEscalates proves a different observed
// transaction is terminal operator attention and never sends.
func TestSweepReconciliationObservedMismatchEscalates(t *testing.T) {
	fixture, prepared := driveSweepToReconciliation(t)
	lease := claimSweepReconciliationLease(t, fixture)

	foreign := append(prepared.SignedTransactionBytes(), 0x00)
	observation, err := evmsweep.NewFoundSweepReconciliationObservation(
		preparationProviderID, prepared.TxHash, foreign,
	)
	if err != nil {
		t.Fatalf("build mismatched observation: %v", err)
	}
	outcome, authorization, err := fixture.store.ApplySweepReconciliationObservation(
		t.Context(), lease, observation, time.Second,
	)
	if !errors.Is(err, evmsweep.ErrSweepReconciliationEscalated) {
		t.Fatalf("apply mismatched observation error = %v, want escalated", err)
	}
	if authorization != nil {
		t.Fatal("a mismatched observation must never authorize a send")
	}
	if outcome.Kind != evmsweep.SweepReconciliationAttentionNoSend {
		t.Fatalf("outcome kind = %s, want operator_attention_no_send", outcome.Kind)
	}

	state := sweepReconciliationState(t, fixture.db, prepared)
	if state.CaseStatus != "operator_attention" ||
		state.Execution != "reconciliation_required" ||
		state.Allocation != "reconciliation_required" ||
		state.Attempts != 1 {
		t.Fatalf("escalated state = %+v", state)
	}
}

// TestSweepReconciliationNonceDriftRetriesWithoutSend proves only an exact
// pending nonce may reach a send authorization.
func TestSweepReconciliationNonceDriftRetriesWithoutSend(t *testing.T) {
	for _, test := range []struct {
		name     string
		delta    int64
		wantCode string
	}{
		{name: "ahead", delta: 1, wantCode: "reconciliation_nonce_ahead"},
		{name: "behind", delta: -1, wantCode: "reconciliation_nonce_behind"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture, prepared := driveSweepToReconciliation(t)
			lease := claimSweepReconciliationLease(t, fixture)

			observation, err := evmsweep.NewNotFoundSweepReconciliationObservation(
				preparationProviderID,
				uint64(int64(lease.Nonce)+test.delta),
			)
			if err != nil {
				t.Fatalf("build not-found observation: %v", err)
			}
			outcome, authorization, err := fixture.store.ApplySweepReconciliationObservation(
				t.Context(), lease, observation, time.Second,
			)
			if err != nil {
				t.Fatalf("apply drifted observation: %v", err)
			}
			if authorization != nil {
				t.Fatal("a drifted pending nonce must never authorize a send")
			}
			if outcome.Kind != evmsweep.SweepReconciliationRetryNoSend ||
				outcome.Code != test.wantCode {
				t.Fatalf("outcome = %+v, want retry %s", outcome, test.wantCode)
			}

			state := sweepReconciliationState(t, fixture.db, prepared)
			if state.CaseStatus != "retry" || state.Attempts != 1 ||
				state.LastSafeCode == nil || *state.LastSafeCode != test.wantCode {
				t.Fatalf("retry state = %+v", state)
			}
		})
	}
}

// TestSweepReconciliationExactNonceRebroadcastsExactBytes proves the only send
// path: an exact pending nonce opens one fenced attempt, the callback receives
// the exact persisted bytes, and acceptance resolves the case.
func TestSweepReconciliationExactNonceRebroadcastsExactBytes(t *testing.T) {
	fixture, prepared := driveSweepToReconciliation(t)
	lease := claimSweepReconciliationLease(t, fixture)

	observation, err := evmsweep.NewNotFoundSweepReconciliationObservation(
		preparationProviderID, lease.Nonce,
	)
	if err != nil {
		t.Fatalf("build not-found observation: %v", err)
	}
	outcome, authorization, err := fixture.store.ApplySweepReconciliationObservation(
		t.Context(), lease, observation, time.Second,
	)
	if err != nil {
		t.Fatalf("apply exact-nonce observation: %v", err)
	}
	if authorization == nil {
		t.Fatal("an exact pending nonce must authorize exactly one rebroadcast")
	}
	if outcome.Kind != evmsweep.SweepReconciliationRebroadcastStarted ||
		authorization.AttemptNumber != 2 ||
		authorization.TxHash != prepared.TxHash ||
		authorization.Nonce != lease.Nonce {
		t.Fatalf("authorization = %+v outcome = %+v", authorization, outcome)
	}

	started := sweepReconciliationState(t, fixture.db, prepared)
	if started.CaseStatus != "running" || started.Attempts != 2 ||
		started.Execution != "reconciliation_required" {
		t.Fatalf("started rebroadcast state = %+v", started)
	}

	sends := 0
	rebroadcast, err := fixture.store.RebroadcastSweepReconciliation(
		t.Context(), *authorization, 30*time.Second, time.Second, time.Second,
		func(_ context.Context, network uuid.UUID, source string) (uint64, error) {
			if network != authorization.BlockchainID ||
				source != authorization.SourceAddress {
				t.Fatal("pending nonce callback received drifted identity")
			}
			return authorization.Nonce, nil
		},
		func(_ context.Context, request evmsweep.SweepRebroadcastRequest) (string, error) {
			sends++
			if string(request.SignedTransactionBytes()) !=
				string(prepared.SignedTransactionBytes()) {
				t.Fatal("rebroadcast did not receive the exact persisted bytes")
			}
			return prepared.TxHash, nil
		},
	)
	if err != nil {
		t.Fatalf("rebroadcast exact bytes: %v", err)
	}
	if sends != 1 {
		t.Fatalf("raw sends = %d, want 1", sends)
	}
	if rebroadcast.Kind != evmsweep.SweepReconciliationRebroadcastAccepted {
		t.Fatalf("rebroadcast kind = %s, want accepted", rebroadcast.Kind)
	}

	state := sweepReconciliationState(t, fixture.db, prepared)
	if state.Execution != "broadcast" || state.Allocation != "broadcast" ||
		state.CaseStatus != "resolved" || state.Attempts != 2 {
		t.Fatalf("accepted rebroadcast state = %+v", state)
	}
	if state.Resolution == nil || *state.Resolution != "rebroadcast_accepted" {
		t.Fatalf("resolution code = %v, want rebroadcast_accepted", state.Resolution)
	}
}

// TestSweepRebroadcastFinalNonceDriftProvesNoSend proves the final pre-send
// gate records a proven no-send rejection rather than false ambiguity.
func TestSweepRebroadcastFinalNonceDriftProvesNoSend(t *testing.T) {
	fixture, prepared := driveSweepToReconciliation(t)
	authorization := authorizeSweepRebroadcastForTest(t, fixture)

	sends := 0
	outcome, err := fixture.store.RebroadcastSweepReconciliation(
		t.Context(), authorization, 30*time.Second, time.Second, time.Second,
		func(context.Context, uuid.UUID, string) (uint64, error) {
			return authorization.Nonce + 1, nil
		},
		func(context.Context, evmsweep.SweepRebroadcastRequest) (string, error) {
			sends++
			return "", errors.New("send must never be authorized")
		},
	)
	if err != nil {
		t.Fatalf("rebroadcast with drifted final nonce: %v", err)
	}
	if sends != 0 {
		t.Fatal("drifted final nonce reached the raw send callback")
	}
	if outcome.Kind != evmsweep.SweepReconciliationRetryNoSend {
		t.Fatalf("outcome kind = %s, want retry_no_send", outcome.Kind)
	}

	state := sweepReconciliationState(t, fixture.db, prepared)
	if state.CaseStatus != "retry" || state.Attempts != 2 {
		t.Fatalf("no-send state = %+v", state)
	}
	assertSweepRebroadcastAttempt(t, fixture.db, authorization, "rejected")
}

// TestSweepRebroadcastSendFailureStaysAmbiguous proves an uncertain send keeps
// the exact bytes and nonce owned by reconciliation.
func TestSweepRebroadcastSendFailureStaysAmbiguous(t *testing.T) {
	fixture, prepared := driveSweepToReconciliation(t)
	authorization := authorizeSweepRebroadcastForTest(t, fixture)

	outcome, err := fixture.store.RebroadcastSweepReconciliation(
		t.Context(), authorization, 30*time.Second, time.Second, time.Second,
		func(context.Context, uuid.UUID, string) (uint64, error) {
			return authorization.Nonce, nil
		},
		func(context.Context, evmsweep.SweepRebroadcastRequest) (string, error) {
			return "", errors.New("provider timeout")
		},
	)
	if err != nil {
		t.Fatalf("rebroadcast with failed send: %v", err)
	}
	if outcome.Kind != evmsweep.SweepReconciliationRebroadcastAmbiguous {
		t.Fatalf("outcome kind = %s, want rebroadcast_ambiguous", outcome.Kind)
	}

	state := sweepReconciliationState(t, fixture.db, prepared)
	if state.CaseStatus != "retry" ||
		state.Execution != "reconciliation_required" ||
		state.Allocation != "reconciliation_required" ||
		state.Attempts != 2 {
		t.Fatalf("ambiguous rebroadcast state = %+v", state)
	}
	assertSweepRebroadcastAttempt(t, fixture.db, authorization, "ambiguous")
}

func authorizeSweepRebroadcastForTest(
	t *testing.T,
	fixture preparedFixture,
) evmsweep.SweepRebroadcastAuthorization {
	t.Helper()
	lease := claimSweepReconciliationLease(t, fixture)
	observation, err := evmsweep.NewNotFoundSweepReconciliationObservation(
		preparationProviderID, lease.Nonce,
	)
	if err != nil {
		t.Fatalf("build not-found observation: %v", err)
	}
	_, authorization, err := fixture.store.ApplySweepReconciliationObservation(
		t.Context(), lease, observation, time.Second,
	)
	if err != nil {
		t.Fatalf("authorize rebroadcast: %v", err)
	}
	if authorization == nil {
		t.Fatal("exact pending nonce did not authorize a rebroadcast")
	}
	return *authorization
}

func assertSweepRebroadcastAttempt(
	t *testing.T,
	db *gorm.DB,
	authorization evmsweep.SweepRebroadcastAuthorization,
	wantStatus string,
) {
	t.Helper()
	var attempt struct {
		Status   string  `gorm:"column:status"`
		Provider *string `gorm:"column:provider_reference"`
		SafeCode *string `gorm:"column:safe_error_code"`
	}
	if err := db.Raw(`
		SELECT status, provider_reference, safe_error_code
		  FROM evm_sweep_broadcast_attempts
		 WHERE id = ? AND attempt_token = ?
		   AND reconciliation_case_id = ?
	`, authorization.BroadcastAttemptID, authorization.BroadcastAttemptToken,
		authorization.CaseID).Scan(&attempt).Error; err != nil {
		t.Fatalf("read rebroadcast attempt: %v", err)
	}
	if attempt.Status != wantStatus {
		t.Fatalf("rebroadcast attempt status = %s, want %s", attempt.Status, wantStatus)
	}
	if attempt.SafeCode == nil {
		t.Fatal("terminal rebroadcast attempt must record a safe error code")
	}
	if attempt.Provider != nil {
		t.Fatal("a non-accepted rebroadcast must not record a provider reference")
	}
}
