package repositories_test

import (
	"bytes"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const sweepFeeBelowBaseCode = "reconciliation_max_fee_below_base_fee"

func signedSweepLeg(t *testing.T, prepared evmsweep.PreparedSweepAttempt) *types.Transaction {
	t.Helper()
	var signed types.Transaction
	if err := signed.UnmarshalBinary(prepared.SignedTransactionBytes()); err != nil {
		t.Fatal(err)
	}
	return &signed
}

func TestAnUnderpricedEVMSweepLegIsNotSentAgainFromReconciliation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		aboveCap int64
		sent     int
	}{
		"base fee one above the cap": {aboveCap: 1},
		"base fee at the cap":        {aboveCap: 0, sent: 1},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared := driveSweepToReconciliation(t)
			signed := signedSweepLeg(t, prepared)
			node := &recoveryNode{
				pending: prepared.Nonce,
				baseFee: new(big.Int).Add(signed.GasFeeCap(), big.NewInt(tc.aboveCap)),
			}
			// A grace past the run: under load its eviction pass would send again what the reconciliation just sent.
			runSweepLaneTask(t, newRecoveryWorkerWithGrace(t, fixture.db, fixture, node, time.Minute),
				"canonical-evm-sweep-reconciliation")
			if len(node.sent) != tc.sent {
				t.Fatalf("sent %d times, want %d", len(node.sent), tc.sent)
			}
			if tc.sent > 0 {
				return
			}
			state := loadRecoveredSweep(t, fixture, prepared)
			if state.CaseStatus != "retry" || state.LastSafeCode == nil ||
				*state.LastSafeCode != sweepFeeBelowBaseCode || state.Attempts != 1 {
				t.Fatalf("an underpriced leg left the case %+v, want a retry naming the fee and no attempt", state)
			}
		})
	}
}

// spikeTicks runs the reconciliation task once per retry delay, past the case's whole budget.
func spikeTicks(t *testing.T, db *gorm.DB, fixture preparedFixture, node *recoveryNode, ticks int) {
	t.Helper()
	worker := newRecoveryWorker(t, db, fixture, node)
	for tick := 0; tick < ticks; tick++ {
		runSweepLaneTask(t, worker, "canonical-evm-sweep-reconciliation")
		time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	}
}

// A fee that stays too low is back-pressure: the case keeps waiting, spends nothing and moves nothing.
func TestAnEVMSweepLegThatStaysUnderpricedKeepsItsBudget(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	signed := signedSweepLeg(t, prepared)
	node := &recoveryNode{pending: prepared.Nonce, baseFee: aboveCap(signed, 1)}
	spikeTicks(t, fixture.db, fixture, node, 25)
	state := loadRecoveredSweep(t, fixture, prepared)
	if state.CaseStatus != "retry" || state.LastSafeCode == nil || *state.LastSafeCode != sweepFeeBelowBaseCode ||
		state.CaseAttempts != 0 {
		t.Fatalf("after 25 ticks the case is %+v, want a retry naming the fee that spent nothing", state)
	}
	if state.Execution != "reconciliation_required" || state.Allocation != "reconciliation_required" ||
		state.Hold != "active" || state.Attempts != 1 || len(node.sent) != 0 {
		t.Fatalf("an underpriced leg moved: %+v, sent %d", state, len(node.sent))
	}
}

// A spike longer than the whole budget spends none of it; once the fee falls under the cap the exact bytes go out.
func TestATransientBaseFeeSpikeNeverStrandsAnAmbiguousSweepLeg(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	signed := signedSweepLeg(t, prepared)
	node := &recoveryNode{pending: prepared.Nonce, baseFee: aboveCap(signed, 1)}
	// As the runtime role: the refund is a write the schema must admit for it.
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		spikeTicks(t, runtime, fixture, node, 25)
	})
	if state := loadRecoveredSweep(t, fixture, prepared); state.CaseStatus != "retry" || state.CaseAttempts != 0 ||
		len(node.sent) != 0 {
		t.Fatalf("after 25 spike ticks the case is %+v with %d sends, want a retry that spent nothing",
			state, len(node.sent))
	}

	node.baseFee = aboveCap(signed, -1)
	// An hour's grace keeps the resent leg away from the eviction check for the rest of the tick.
	runSweepLaneTask(t, newRecoveryWorkerWithGrace(t, fixture.db, fixture, node, time.Hour),
		"canonical-evm-sweep-reconciliation")
	if len(node.sent) != 1 || !bytes.Equal(node.sent[0], prepared.SignedTransactionBytes()) {
		t.Fatalf("sent %d times after the spike, want the exact persisted bytes once", len(node.sent))
	}
	state := loadRecoveredSweep(t, fixture, prepared)
	if state.CaseStatus != "resolved" || state.Resolution == nil || *state.Resolution != "rebroadcast_accepted" ||
		state.Execution != "broadcast" || state.Hold != "active" {
		t.Fatalf("after the spike the leg is %+v, want it rebroadcast and its hold kept", state)
	}
}

// The spike arrives on the claim that reaches the budget: that claim is refunded too, never escalated.
func TestAFeeSpikeOnTheLastSweepAttemptStillSpendsNothing(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	for {
		lease := claimSweepReconciliationLease(t, fixture)
		if _, err := fixture.store.RetrySweepReconciliation(t.Context(), lease, recoveryRetryDelay,
			"reconciliation_nonce_ahead"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
		if lease.AttemptCount == lease.MaxAttempts-1 {
			break
		}
	}
	signed := signedSweepLeg(t, prepared)
	spikeTicks(t, fixture.db, fixture, &recoveryNode{pending: prepared.Nonce, baseFee: aboveCap(signed, 1)}, 3)
	if state := loadRecoveredSweep(t, fixture, prepared); state.CaseStatus != "retry" || state.CaseAttempts != 19 ||
		state.LastSafeCode == nil || *state.LastSafeCode != sweepFeeBelowBaseCode {
		t.Fatalf("a spike on the last attempt left the case %+v, want a retry still at 19", state)
	}
}

// The refund is the only way an attempt comes back, and it needs its own proof that nothing was sent.
func TestTheSchemaRefundsASweepClaimOnlyWhenBackPressureSentNothing(t *testing.T) {
	t.Parallel()
	const refund = `
		UPDATE evm_sweep_reconciliation_cases
		   SET status = 'retry', attempt_count = attempt_count - 1,
		       next_attempt_at = clock_timestamp() + interval '1 hour',
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_safe_error_code = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE evm_sweep_leg_execution_id = ? AND status = 'running'`
	const refusal = "EVM sweep reconciliation retry requires terminalized send evidence and a classified schedule"
	const (
		lookupCode  = "reconciliation_lookup_failed"
		preSendCode = "reconciliation_pre_send_failed"
		driftCode   = "reconciliation_nonce_ahead"
	)
	for name, tc := range map[string]struct {
		code string
		// The code the claim's own rebroadcast attempt was rejected on; "" opens none.
		rejectedOn string
		refused    bool
	}{
		"the fee, nothing sent":                     {code: sweepFeeBelowBaseCode},
		"an unanswered lookup, nothing sent":        {code: lookupCode},
		"a pre-send read that failed, rejected":     {code: preSendCode, rejectedOn: preSendCode},
		"another code":                              {code: driftCode, refused: true},
		"the fee, an attempt was rejected":          {code: sweepFeeBelowBaseCode, rejectedOn: driftCode, refused: true},
		"a lookup code, an attempt was rejected":    {code: lookupCode, rejectedOn: driftCode, refused: true},
		"a pre-send code with no rejected attempt":  {code: preSendCode, refused: true},
		"a pre-send code, rejected on another code": {code: preSendCode, rejectedOn: driftCode, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared := driveSweepToReconciliation(t)
			lease := claimSweepReconciliationLease(t, fixture)
			if tc.rejectedOn != "" {
				observation, err := evmsweep.NewNotFoundSweepReconciliationObservation(
					preparationProviderID, prepared.Nonce)
				if err != nil {
					t.Fatal(err)
				}
				_, authorization, err := fixture.store.ApplySweepReconciliationObservation(
					t.Context(), lease, observation, time.Hour)
				if err != nil || authorization == nil {
					t.Fatalf("open the rebroadcast attempt: %v", err)
				}
				testutil.MustExec(t, fixture.db, `
					UPDATE evm_sweep_broadcast_attempts
					   SET status = 'rejected', safe_error_code = ?,
					       safe_context = '{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"rejected"}'::jsonb,
					       completed_at = clock_timestamp(), updated_at = clock_timestamp()
					 WHERE id = ?`, tc.rejectedOn, authorization.BroadcastAttemptID)
			}
			err := fixture.db.Exec(refund, tc.code, prepared.ExecutionID).Error
			if !tc.refused {
				if err != nil {
					t.Fatalf("the refund of a claim that sent nothing was refused: %v", err)
				}
				if state := loadRecoveredSweep(t, fixture, prepared); state.CaseAttempts != 0 {
					t.Fatalf("the refunded case is %+v, want no attempt spent", state)
				}
				return
			}
			testutil.RequireRefusal(t, err, "40001", refusal, "refund with "+name)
		})
	}
}

// escalateSweepOnAnUnderpricedFee leaves the case where a spike longer than the budget used to: in attention on the fee.
func escalateSweepOnAnUnderpricedFee(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) {
	t.Helper()
	claimSweepReconciliationLease(t, fixture)
	testutil.MustExec(t, fixture.db, `
		UPDATE evm_sweep_reconciliation_cases
		   SET status = 'operator_attention', next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_safe_error_code = ?, last_error_at = clock_timestamp(),
		       attention_reason_code = 'reconciliation_attempts_exhausted',
		       attention_requested_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE evm_sweep_leg_execution_id = ? AND status = 'running'`, sweepFeeBelowBaseCode, prepared.ExecutionID)
	if state := loadRecoveredSweep(t, fixture, prepared); state.CaseStatus != "operator_attention" {
		t.Fatalf("the fixture is not an escalated fee case: %+v", state)
	}
}

func TestAnEscalatedUnderpricedSweepLegIsSentAgainOnceTheFeeFalls(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		node func(*testing.T, preparedFixture, *types.Transaction) *recoveryNode
		sent int
	}{
		"the fee fell under the cap": {sent: 1,
			node: func(_ *testing.T, _ preparedFixture, signed *types.Transaction) *recoveryNode {
				return &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: aboveCap(signed, -1)}
			}},
		"the fee is still above the cap": {
			node: func(_ *testing.T, _ preparedFixture, signed *types.Transaction) *recoveryNode {
				return &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: aboveCap(signed, 1)}
			}},
		// At the scanner's block only: at a confirmed one the proof would release the leg instead.
		"another transaction took the nonce": {
			node: func(t *testing.T, fixture preparedFixture, signed *types.Transaction) *recoveryNode {
				hashes := deepenSweepConfirmations(t, fixture, 2, fixture.block.Position+1)
				return &recoveryNode{baseFee: aboveCap(signed, -1), noncesAt: map[common.Hash]uint64{
					hashes[fixture.block.Position]:   signed.Nonce(),
					hashes[fixture.block.Position+1]: signed.Nonce() + 1,
				}}
			}},
		"the node still holds it": {
			node: func(_ *testing.T, _ preparedFixture, signed *types.Transaction) *recoveryNode {
				return &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: aboveCap(signed, -1), found: signed}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared := driveSweepToReconciliation(t)
			escalateSweepOnAnUnderpricedFee(t, fixture, prepared)
			node := tc.node(t, fixture, signedSweepLeg(t, prepared))
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				if err := runReconciliation(newRecoveryWorker(t, runtime, fixture, node)); err != nil {
					t.Fatalf("reconcile: %v", err)
				}
			})
			if len(node.sent) != tc.sent {
				t.Fatalf("sent %d times, want %d", len(node.sent), tc.sent)
			}
			for _, wire := range node.sent {
				if !bytes.Equal(wire, prepared.SignedTransactionBytes()) {
					t.Fatal("the resend was not the persisted bytes")
				}
			}
			// Nothing moves until the bytes land; adoption then takes the escalated case.
			if state := loadRecoveredSweep(t, fixture, prepared); state.CaseStatus != "operator_attention" ||
				state.Execution != "reconciliation_required" || state.Hold != "active" || state.Attempts != 1 {
				t.Fatalf("a resend moved the leg: %+v", state)
			}
			if flags := loadLegFlags(t, fixture, prepared); len(flags) != 0 {
				t.Fatalf("an escalated leg was flagged: %+v", flags)
			}
		})
	}
}

// A case escalated on any code no longer owns the leg: its exact bytes go out while the nonce is ours.
func TestAnEscalatedSweepLegOnAnyCodeIsSentAgain(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	escalateSweepByRefusedResends(t, fixture, prepared)
	before := loadRecoveredSweep(t, fixture, prepared)
	signed := signedSweepLeg(t, prepared)
	node := &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: aboveCap(signed, -1)}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runReconciliation(newRecoveryWorker(t, runtime, fixture, node)); err != nil {
			t.Fatal(err)
		}
	})
	if len(node.sent) != 1 || !bytes.Equal(node.sent[0], prepared.SignedTransactionBytes()) {
		t.Fatalf("an escalated leg was sent %d times, want its exact persisted bytes once", len(node.sent))
	}
	after := loadRecoveredSweep(t, fixture, prepared)
	if before.LastSafeCode == nil || *before.LastSafeCode != "reconciliation_send_ambiguous" ||
		after.CaseStatus != "operator_attention" || after.Execution != "reconciliation_required" ||
		after.Hold != "active" || after.Attempts != before.Attempts {
		t.Fatalf("the resend moved the leg: before %+v, after %+v", before, after)
	}
	if flags := loadLegFlags(t, fixture, prepared); len(flags) != 0 {
		t.Fatalf("an escalated leg was flagged: %+v", flags)
	}
}

// Evidence that no longer proves itself stays the operator's, even when its bytes still decode.
func TestASweepLegEscalatedOnInvalidEvidenceIsNotSentAgain(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	testutil.MustExec(t, fixture.db,
		`ALTER TABLE evm_sweep_signed_transaction_intents DISABLE TRIGGER evm_sweep_signed_intents_immutable`)
	testutil.MustExec(t, fixture.db, `UPDATE evm_sweep_signed_transaction_intents SET signed_transaction_sha256 = ?
		 WHERE evm_sweep_leg_execution_id = ?`, make([]byte, 32), prepared.ExecutionID)
	testutil.MustExec(t, fixture.db,
		`ALTER TABLE evm_sweep_signed_transaction_intents ENABLE TRIGGER evm_sweep_signed_intents_immutable`)
	signed := signedSweepLeg(t, prepared)
	node := &recoveryNode{pending: signed.Nonce(), canonicalNonce: signed.Nonce(), baseFee: aboveCap(signed, -1)}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := newRecoveryWorker(t, runtime, fixture, node)
		for tick := 0; tick < 2; tick++ {
			if err := runReconciliation(worker); err != nil {
				t.Fatalf("reconcile tick %d: %v", tick, err)
			}
		}
	})
	if state := loadRecoveredSweep(t, fixture, prepared); state.CaseStatus != "operator_attention" ||
		state.Attention == nil || *state.Attention != "reconciliation_evidence_invalid" {
		t.Fatalf("the case is %+v, want it parked on invalid evidence", state)
	}
	if len(node.sent) != 0 {
		t.Fatalf("bytes whose evidence is invalid were sent %d times", len(node.sent))
	}
}

const (
	legFeeAttentionCode  = "max_fee_below_base_fee"
	legNonceConsumedCode = "nonce_consumed_elsewhere"
)

// Empty where the column is NULL.
type legFlag struct {
	Reason      string `gorm:"column:reason_code"`
	Generation  int64  `gorm:"column:generation"`
	Status      string `gorm:"column:status"`
	Attention   string `gorm:"column:attention_reason_code"`
	LastSafe    string `gorm:"column:last_safe_error_code"`
	CreatedBy   string `gorm:"column:created_by"`
	Resolution  string `gorm:"column:resolution_code"`
	ResolvedBy  string `gorm:"column:resolution_actor_id"`
	AttemptLink string `gorm:"column:broadcast_attempt_id"`
}

func loadLegFlags(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) []legFlag {
	t.Helper()
	var flags []legFlag
	if err := fixture.db.Raw(`
		SELECT reason_code, generation, status,
		       COALESCE(attention_reason_code, '') AS attention_reason_code,
		       COALESCE(last_safe_error_code, '') AS last_safe_error_code, created_by,
		       COALESCE(resolution_code, '') AS resolution_code,
		       COALESCE(resolution_actor_id, '') AS resolution_actor_id,
		       COALESCE(broadcast_attempt_id::text, '') AS broadcast_attempt_id
		  FROM evm_sweep_reconciliation_cases
		 WHERE evm_sweep_leg_execution_id = ? AND reason_code IN ?
		 ORDER BY generation`, prepared.ExecutionID,
		[]string{legFeeAttentionCode, legNonceConsumedCode}).Scan(&flags).Error; err != nil {
		t.Fatal(err)
	}
	return flags
}

func aboveCap(signed *types.Transaction, by int64) *big.Int {
	return new(big.Int).Add(signed.GasFeeCap(), big.NewInt(by))
}

func TestABroadcastEVMSweepLegBelowTheBaseFeeIsFlaggedNotSent(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		held  bool
		above int64
		flags int
		sent  int
	}{
		"evicted, one above the cap": {above: 1, flags: 1},
		"held, one above the cap":    {held: true, above: 1, flags: 1},
		"evicted, at the cap":        {sent: 1},
		"held, at the cap":           {held: true},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared, signed := evictionFixture(t)
			node := &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: aboveCap(signed, tc.above)}
			if tc.held {
				node.found = signed
			}
			// Twice, as the runtime role: a second tick finds the flag and opens nothing.
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				worker := newRecoveryWorker(t, runtime, fixture, node)
				for tick := 0; tick < 2; tick++ {
					if err := runReconciliation(worker); err != nil {
						t.Fatalf("tick %d: %v", tick, err)
					}
				}
			})
			if len(node.sent) != tc.sent*2 {
				t.Fatalf("sent %d times over two ticks, want %d", len(node.sent), tc.sent*2)
			}
			flags := loadLegFlags(t, fixture, prepared)
			if len(flags) != tc.flags {
				t.Fatalf("%d flags, want %d: %+v", len(flags), tc.flags, flags)
			}
			if tc.flags > 0 {
				if flag := flags[0]; flag.Generation != 2 || flag.Status != "operator_attention" ||
					flag.Attention != legFeeAttentionCode || flag.LastSafe != legFeeAttentionCode ||
					flag.CreatedBy != "evm-recovery-worker" || flag.AttemptLink != "" {
					t.Fatalf("the flag is %+v", flag)
				}
			}
			if state := loadEvictedLeg(t, fixture, prepared); state.Execution != "broadcast" ||
				state.Allocation != "broadcast" || state.Hold != "active" || sweepAttempts(t, fixture, prepared) != 1 {
				t.Fatalf("flagging moved the leg: %+v", state)
			}
		})
	}
}

// Its nonce taken at the scanner's block, not yet at a confirmed one: flagged for an operator, not released.
func TestAnEVMSweepLegWhoseNonceWentElsewhereIsFlaggedNotReleased(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictionFixture(t)
	hashes := deepenSweepConfirmations(t, fixture, 2, fixture.block.Position+1)
	node := &recoveryNode{noncesAt: map[common.Hash]uint64{
		hashes[fixture.block.Position]:   signed.Nonce(),
		hashes[fixture.block.Position+1]: signed.Nonce() + 1,
	}}
	// Twice, as the runtime role: a second tick finds the flag and opens nothing.
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := newRecoveryWorker(t, runtime, fixture, node)
		for tick := 0; tick < 2; tick++ {
			if err := runReconciliation(worker); err != nil {
				t.Fatalf("tick %d: %v", tick, err)
			}
		}
	})
	flags := loadLegFlags(t, fixture, prepared)
	if len(flags) != 1 || flags[0].Reason != legNonceConsumedCode || flags[0].Generation != 3 ||
		flags[0].Status != "operator_attention" || flags[0].Attention != legNonceConsumedCode ||
		flags[0].AttemptLink != "" || len(node.sent) != 0 {
		t.Fatalf("flags %+v, sent %d; want one consumed-nonce flag at generation 3 and no send", flags, len(node.sent))
	}
	// Nothing is released and the address lane stays held: an operator decides.
	if state := loadEvictedLeg(t, fixture, prepared); state.Execution != "broadcast" ||
		state.Allocation != "broadcast" || state.Hold != "active" || state.Item != "reserved" {
		t.Fatalf("the flagged leg moved: %+v", state)
	}
}

// Stuck below the base fee, then its nonce went elsewhere: each is its own flag.
func TestAnEVMSweepLegCarriesAFlagForEachReason(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictionFixture(t)
	node := &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: aboveCap(signed, 1), found: signed}
	worker := newRecoveryWorker(t, fixture.db, fixture, node)
	if err := runReconciliation(worker); err != nil {
		t.Fatal(err)
	}
	node.found, node.canonicalNonce = nil, signed.Nonce()+1
	if err := runReconciliation(worker); err != nil {
		t.Fatal(err)
	}
	flags := loadLegFlags(t, fixture, prepared)
	if len(flags) != 2 || flags[0].Reason != legFeeAttentionCode || flags[1].Reason != legNonceConsumedCode {
		t.Fatalf("flags %+v, want the fee flag and then the consumed-nonce flag", flags)
	}
}

// A mined transaction is not a stuck one.
func TestAMinedEVMSweepLegIsNeverFlagged(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictionFixture(t)
	node := &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: aboveCap(signed, 1), found: signed, mined: true}
	if err := runReconciliation(newRecoveryWorker(t, fixture.db, fixture, node)); err != nil {
		t.Fatal(err)
	}
	if flags := loadLegFlags(t, fixture, prepared); len(flags) != 0 || len(node.sent) != 0 ||
		len(node.nonceReads) != 0 {
		t.Fatalf("flagged %+v, sent %d, read the nonce %d times; want none", flags, len(node.sent), len(node.nonceReads))
	}
}

// Its reconciliation case holds generation 1; the flag sits beside it.
func TestAnEVMSweepLegReconciledEarlierIsFlaggedBesideItsCase(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	signed := signedSweepLeg(t, prepared)
	runSweepLaneTask(t, newRecoveryWorker(t, fixture.db, fixture, &recoveryNode{found: signed}),
		"canonical-evm-sweep-reconciliation")
	if state := sweepReconciliationState(t, fixture.db, prepared); state.CaseStatus != "resolved" ||
		state.Execution != "broadcast" {
		t.Fatalf("the node's exact bytes left the leg %+v, want it broadcast", state)
	}
	time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	node := &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: aboveCap(signed, 1)}
	if err := runReconciliation(newRecoveryWorker(t, fixture.db, fixture, node)); err != nil {
		t.Fatal(err)
	}
	if flags := loadLegFlags(t, fixture, prepared); len(flags) != 1 || flags[0].Generation != 2 {
		t.Fatalf("flags %+v, want one at generation 2", flags)
	}
}

func TestAFlaggedEVMSweepLegClosesItsFlagOnceItLands(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		closed bool
		reason string
	}{
		"underpriced, then it landed":      {closed: true, reason: legFeeAttentionCode},
		"consumed, then it landed":         {closed: true, reason: legNonceConsumedCode},
		"underpriced, a reorg reverted it": {reason: legFeeAttentionCode},
	} {
		closed := tc.closed
		t.Run(name, func(t *testing.T) {
			fixture, prepared, signed := evictionFixture(t)
			node := &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: aboveCap(signed, 1)}
			if tc.reason == legNonceConsumedCode {
				node.canonicalNonce++
			}
			if err := runReconciliation(newRecoveryWorker(t, fixture.db, fixture, node)); err != nil {
				t.Fatal(err)
			}
			if closed {
				seedSweepCanonicalTransaction(t, fixture, prepared.TxHash, "detected")
				// Settlement does not wait on the flag.
				if result, err := settleSweepOnce(t, fixture); err != nil || !result.Linked {
					t.Fatalf("settle the flagged leg = %+v, %v; want it linked", result, err)
				}
			} else {
				seedRevertedSweepTransaction(t, fixture, prepared.TxHash)
			}
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				if err := runReconciliation(newRecoveryWorker(t, runtime, fixture, node)); err != nil {
					t.Fatal(err)
				}
			})
			flags := loadLegFlags(t, fixture, prepared)
			if len(flags) != 1 {
				t.Fatalf("%d flags, want the one", len(flags))
			}
			flag := flags[0]
			if flag.Reason != tc.reason {
				t.Fatalf("the flag says %s, want %s", flag.Reason, tc.reason)
			}
			if !closed {
				if flag.Status != "operator_attention" {
					t.Fatalf("a reverted landing closed the flag: %+v", flag)
				}
				return
			}
			if flag.Status != "resolved" || flag.Resolution != "observed_exact_transaction" ||
				flag.ResolvedBy != "evm-recovery-worker" || flag.Attention != tc.reason {
				t.Fatalf("the landed flag is %+v, want it closed by the worker, its reason kept", flag)
			}
		})
	}
}

func TestTheSchemaHoldsAnAttentionCaseBesideALegToItsShape(t *testing.T) {
	t.Parallel()
	const insert = `
		INSERT INTO evm_sweep_reconciliation_cases (
			id, blockchain_id, evm_sweep_leg_execution_id, signed_transaction_intent_id,
			broadcast_attempt_id, generation, reason_code, status, next_attempt_at,
			attention_reason_code, attention_requested_at, created_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, clock_timestamp(), 'schema-probe')`
	type row struct {
		attempt    *uuid.UUID
		generation int
		status     string
		reason     string
	}
	flag := func(fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt, shape row) error {
		if shape.reason == "" {
			shape.reason = legFeeAttentionCode
		}
		return fixture.db.Exec(insert, uuid.New(), fixture.asset.BlockchainID, prepared.ExecutionID,
			prepared.SignedIntentID, shape.attempt, shape.generation, shape.reason, shape.status,
			shape.reason).Error
	}
	good := row{generation: 2, status: "operator_attention"}
	const shapeRefusal = "an attention case opens in attention at its reason's generation, with no attempt"
	for name, tc := range map[string]struct {
		broadcast bool
		shape     func(evmsweep.PreparedSweepAttempt) row
		message   string
	}{
		"generation 1": {broadcast: true, message: shapeRefusal,
			shape: func(evmsweep.PreparedSweepAttempt) row { return row{generation: 1, status: "operator_attention"} }},
		"an attempt": {broadcast: true, message: shapeRefusal,
			shape: func(prepared evmsweep.PreparedSweepAttempt) row {
				return row{attempt: &prepared.BroadcastAttemptID, generation: 2, status: "operator_attention"}
			}},
		"pending": {broadcast: true, message: shapeRefusal,
			shape: func(evmsweep.PreparedSweepAttempt) row { return row{generation: 2, status: "pending"} }},
		"a consumed nonce at the fee's generation": {broadcast: true, message: shapeRefusal,
			shape: func(evmsweep.PreparedSweepAttempt) row {
				return row{generation: 2, status: "operator_attention", reason: legNonceConsumedCode}
			}},
		"a leg in reconciliation": {message: "an attention case needs a broadcast leg",
			shape: func(evmsweep.PreparedSweepAttempt) row { return good }},
	} {
		t.Run(name, func(t *testing.T) {
			var fixture preparedFixture
			var prepared evmsweep.PreparedSweepAttempt
			if tc.broadcast {
				fixture, prepared = seedBroadcastSweep(t)
			} else {
				fixture, prepared = driveSweepToReconciliation(t)
			}
			err := flag(fixture, prepared, tc.shape(prepared))
			if postgresCode(err) != "23514" || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("an attention case shaped as %s = %v, want %q", name, err, tc.message)
			}
		})
	}
	t.Run("one per signed leg and reason", func(t *testing.T) {
		fixture, prepared := seedBroadcastSweep(t)
		if err := flag(fixture, prepared, good); err != nil {
			t.Fatalf("the fee attention case was refused: %v", err)
		}
		consumed := row{generation: 3, status: "operator_attention", reason: legNonceConsumedCode}
		if err := flag(fixture, prepared, consumed); err != nil {
			t.Fatalf("the consumed-nonce case beside it was refused: %v", err)
		}
		err := flag(fixture, prepared, good)
		if postgresCode(err) != "23505" || !strings.Contains(err.Error(), "uq_evm_sweep_reconciliation_generation") {
			t.Fatalf("a second fee attention case for the leg = %v, want the generation uniqueness", err)
		}
	})
}
