package evmoutbound

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

type spikeCase struct {
	Status       string  `gorm:"column:status"`
	Attention    *string `gorm:"column:attention_reason_code"`
	LastSafeCode *string `gorm:"column:last_safe_error_code"`
	AttemptCount int     `gorm:"column:attempt_count"`
	Fence        int64   `gorm:"column:lease_fencing_token"`
	Resolution   *string `gorm:"column:resolution_code"`
}

func (state spikeCase) String() string {
	text := func(value *string) string {
		if value == nil {
			return "-"
		}
		return *value
	}
	return fmt.Sprintf("%s attention=%s last=%s attempts=%d fence=%d resolution=%s", state.Status,
		text(state.Attention), text(state.LastSafeCode), state.AttemptCount, state.Fence, text(state.Resolution))
}

func loadSpikeCase(t *testing.T, fixture reconciliationFixture) spikeCase {
	t.Helper()
	var state spikeCase
	if err := fixture.db.Raw(`
		SELECT status, attention_reason_code, last_safe_error_code, attempt_count,
		       lease_fencing_token, resolution_code
		  FROM outbound_reconciliation_cases WHERE id = ?`, fixture.caseID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func underCap(signed *types.Transaction) *types.Header {
	return &types.Header{Number: big.NewInt(2), BaseFee: new(big.Int).Sub(signed.GasFeeCap(), big.NewInt(1))}
}

// A spike longer than the whole budget spends none of it; once the fee falls under the cap the exact bytes go out.
func TestATransientBaseFeeSpikeNeverStrandsAnAmbiguousPayout(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	node := underpricedNode(signed, 1)
	// As the runtime role: the refund is a write the schema must admit for it.
	asRuntime(t, fixture.preparationFixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) {
			worker.retryDelay = time.Microsecond
			for tick := 0; tick < 25; tick++ {
				if err := worker.ReconcileNext(t.Context()); err != nil {
					t.Fatalf("spike tick %d: %v", tick, err)
				}
			}
		})
	spiked := loadSpikeCase(t, fixture)
	if spiked.Status != "retry" || spiked.LastSafeCode == nil || *spiked.LastSafeCode != feeBelowBaseCode ||
		spiked.AttemptCount != 0 || spiked.Fence != 25 || len(node.sent) != 0 {
		t.Fatalf("after 25 spike ticks the case is %+v with %d sends, want a retry that spent nothing", spiked,
			len(node.sent))
	}

	node.header = underCap(signed)
	worker := recoveryWorker(t, fixture.store, fixture.blockchainID, node)
	// Keeps the resent payout inside the eviction grace for the rest of the tick.
	worker.retryDelay = time.Hour
	if err := worker.ReconcileNext(t.Context()); err != nil {
		t.Fatalf("the tick after the spike: %v", err)
	}
	if len(node.sent) != 1 || !bytes.Equal(node.sent[0], fixture.prepared.SignedTransactionBytes()) {
		t.Fatalf("sent %d times after the spike, want the exact persisted bytes once", len(node.sent))
	}
	assertWorkerReconciliationState(t, fixture, "resolved", reconciliationRebroadcastResolutionCode,
		"broadcast", fixture.prepared.TxHash)
}

// The spike arrives on the claim that reaches the budget: that claim is refunded too, never escalated.
func TestAFeeSpikeOnTheLastAttemptStillSpendsNothing(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	for {
		lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "budget-walker", time.Minute)
		if err != nil {
			t.Fatalf("walk the budget: %v", err)
		}
		if err := fixture.store.RetryReconciliation(t.Context(), lease, 0,
			reconciliationSendFailedCode); err != nil {
			t.Fatal(err)
		}
		if lease.AttemptCount == lease.MaxAttempts-1 {
			break
		}
	}
	signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	node := underpricedNode(signed, 1)
	worker := recoveryWorker(t, fixture.store, fixture.blockchainID, node)
	for tick := 0; tick < 3; tick++ {
		if err := worker.ReconcileNext(t.Context()); err != nil {
			t.Fatalf("spike tick %d: %v", tick, err)
		}
	}
	if state := loadSpikeCase(t, fixture); state.Status != "retry" || state.AttemptCount != 19 ||
		state.LastSafeCode == nil || *state.LastSafeCode != feeBelowBaseCode {
		t.Fatalf("a spike on the last attempt left the case %+v, want a retry still at 19", state)
	}
}

// The refund is the only way an attempt comes back, and it needs its own proof that nothing was sent.
func TestTheSchemaRefundsAReconciliationClaimOnlyWhenBackPressureSentNothing(t *testing.T) {
	t.Parallel()
	const refund = `
		UPDATE outbound_reconciliation_cases
		   SET status = 'retry', attempt_count = attempt_count - 1,
		       next_attempt_at = clock_timestamp() + interval '1 hour',
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_safe_error_code = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'running'`
	const refusal = "reconciliation attempt count may change only on a fenced claim or exact no-send deferral"
	for name, tc := range map[string]struct {
		code    string
		attempt bool
		refused bool
	}{
		"the fee, nothing sent":                {code: feeBelowBaseCode},
		"an unanswered lookup, nothing sent":   {code: reconciliationLookupFailedCode},
		"an unanswered nonce read":             {code: reconciliationNonceLookupFailedCode},
		"another code":                         {code: reconciliationObservedMismatchCode, refused: true},
		"the fee, an attempt was begun":        {code: feeBelowBaseCode, attempt: true, refused: true},
		"a lookup code, an attempt was begun":  {code: reconciliationLookupFailedCode, attempt: true, refused: true},
		"a nonce code, an attempt was begun":   {code: reconciliationNonceLookupFailedCode, attempt: true, refused: true},
		"a send that failed after it was made": {code: reconciliationSendFailedCode, attempt: true, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedReconciliationFixture(t)
			lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "refund-probe", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if tc.attempt {
				if _, err := fixture.store.PrepareReconciliationRebroadcast(t.Context(), lease); err != nil {
					t.Fatalf("begin the rebroadcast attempt: %v", err)
				}
			}
			err = fixture.db.Exec(refund, tc.code, fixture.caseID).Error
			if !tc.refused {
				if err != nil {
					t.Fatalf("the refund of a claim that sent nothing was refused: %v", err)
				}
				if state := loadSpikeCase(t, fixture); state.AttemptCount != 0 || state.Fence != 1 {
					t.Fatalf("the refunded case is %+v, want no attempt spent and the fence kept", state)
				}
				return
			}
			testutil.RequireRefusal(t, err, "23514", refusal, "refund with "+name)
		})
	}
}

// escalateOnAnUnderpricedFee leaves the case where a spike longer than the budget used to: in attention on the fee.
func escalateOnAnUnderpricedFee(t *testing.T, fixture reconciliationFixture) {
	t.Helper()
	if _, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "budget-walker", time.Minute); err != nil {
		t.Fatalf("claim the case: %v", err)
	}
	testutil.MustExec(t, fixture.db, `
		UPDATE outbound_reconciliation_cases
		   SET status = 'operator_attention', next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_safe_error_code = ?, last_error_at = clock_timestamp(),
		       attention_reason_code = ?, attention_requested_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'running'`, feeBelowBaseCode, reconciliationExhaustedCode, fixture.caseID)
	if state := loadSpikeCase(t, fixture); state.Status != "operator_attention" {
		t.Fatalf("the fixture is not an escalated fee case: %+v", state)
	}
}

func TestAnEscalatedUnderpricedPayoutIsSentAgainOnceTheFeeFalls(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		node func(*types.Transaction) *fakeOutboundNode
		sent int
	}{
		"the fee fell under the cap": {sent: 1, node: func(signed *types.Transaction) *fakeOutboundNode {
			node := evictionNode(signed)
			node.header = underCap(signed)
			return node
		}},
		"the fee is still above the cap": {node: func(signed *types.Transaction) *fakeOutboundNode {
			return underpricedNode(signed, 1)
		}},
		"another transaction took the nonce": {node: func(signed *types.Transaction) *fakeOutboundNode {
			node := evictionNode(signed)
			node.header, node.canonicalNonce = underCap(signed), signed.Nonce()+1
			return node
		}},
		"the node still holds it": {node: func(signed *types.Transaction) *fakeOutboundNode {
			node := evictionNode(signed)
			node.header, node.found, node.pending = underCap(signed), signed, true
			return node
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedReconciliationFixture(t)
			escalateOnAnUnderpricedFee(t, fixture)
			signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
			node := tc.node(signed)
			asRuntime(t, fixture.preparationFixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) {
					if err := worker.ReconcileNext(t.Context()); err != nil {
						t.Fatalf("reconcile: %v", err)
					}
				})
			if len(node.sent) != tc.sent {
				t.Fatalf("sent %d times, want %d", len(node.sent), tc.sent)
			}
			for _, wire := range node.sent {
				if !bytes.Equal(wire, fixture.prepared.SignedTransactionBytes()) {
					t.Fatal("the resend was not the persisted bytes")
				}
			}
			// Nothing moves until the bytes land; adoption then takes the escalated case.
			if state := loadPayoutLane(t, fixture.db, fixture.prepared.WithdrawalID); state.Withdrawal != "signing" ||
				state.Allocation != "reconciliation_required" || state.ActiveHolds != 2 || state.Attempts != 1 {
				t.Fatalf("a resend moved the payout: %+v", state)
			}
			if state := loadSpikeCase(t, fixture); state.Status != "operator_attention" {
				t.Fatalf("the escalated case is %+v", state)
			}
			if cases := loadPayoutFlags(t, fixture.db, fixture.prepared.WithdrawalID); len(cases) != 1 {
				t.Fatalf("an escalated payout was flagged: %+v", cases)
			}
		})
	}
}

// A node that cannot answer for longer than the whole budget spends none of it; once it answers the bytes go out.
func TestANodeOutageLongerThanTheBudgetSpendsNoReconciliationAttempt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		down func(*fakeOutboundNode)
		code string
	}{
		"the lookup fails":     {func(node *fakeOutboundNode) { node.lookupErr = errors.New("provider down") }, reconciliationLookupFailedCode},
		"the nonce read fails": {func(node *fakeOutboundNode) { node.pendingErr = errors.New("rate limited") }, reconciliationNonceLookupFailedCode},
		"the head read fails":  {func(node *fakeOutboundNode) { node.headerErr = errors.New("timeout") }, reconciliationLookupFailedCode},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedReconciliationFixture(t)
			signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
			node := evictionNode(signed)
			node.header = underCap(signed)
			tc.down(node)
			asRuntime(t, fixture.preparationFixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) {
					worker.retryDelay = time.Microsecond
					for tick := 0; tick < 25; tick++ {
						if err := worker.ReconcileNext(t.Context()); err != nil {
							t.Fatalf("outage tick %d: %v", tick, err)
						}
					}
				})
			if state := loadSpikeCase(t, fixture); state.Status != "retry" || state.AttemptCount != 0 ||
				state.Fence != 25 || state.LastSafeCode == nil || *state.LastSafeCode != tc.code || len(node.sent) != 0 {
				t.Fatalf("after 25 unanswered ticks the case is %+v with %d sends, want a %s retry that spent nothing",
					state, len(node.sent), tc.code)
			}

			up := evictionNode(signed)
			up.header = underCap(signed)
			worker := recoveryWorker(t, fixture.store, fixture.blockchainID, up)
			worker.retryDelay = time.Hour
			if err := worker.ReconcileNext(t.Context()); err != nil {
				t.Fatalf("the tick after the outage: %v", err)
			}
			if len(up.sent) != 1 || !bytes.Equal(up.sent[0], fixture.prepared.SignedTransactionBytes()) {
				t.Fatalf("sent %d times after the outage, want the exact persisted bytes once", len(up.sent))
			}
			assertWorkerReconciliationState(t, fixture, "resolved", reconciliationRebroadcastResolutionCode,
				"broadcast", fixture.prepared.TxHash)
		})
	}
}

// Evidence that no longer proves itself stays the operator's, even when its bytes still decode.
func TestAPayoutEscalatedOnInvalidEvidenceIsNotSentAgain(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	setRecoveryTrigger(t, fixture.db, "signed_transaction_intents_immutable", false)
	testutil.MustExec(t, fixture.db, `UPDATE signed_transaction_intents SET signed_transaction_sha256 = ? WHERE id = ?`,
		make([]byte, 32), fixture.prepared.SignedTransactionIntentID)
	setRecoveryTrigger(t, fixture.db, "signed_transaction_intents_immutable", true)
	signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	node := evictionNode(signed)
	node.header = underCap(signed)
	asRuntime(t, fixture.preparationFixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) {
			for tick := 0; tick < 2; tick++ {
				if err := worker.ReconcileNext(t.Context()); err != nil {
					t.Fatalf("reconcile tick %d: %v", tick, err)
				}
			}
		})
	if state := loadSpikeCase(t, fixture); state.Status != "operator_attention" || state.Attention == nil ||
		*state.Attention != reconciliationInvalidCode {
		t.Fatalf("the case is %+v, want it parked on invalid evidence", state)
	}
	if len(node.sent) != 0 {
		t.Fatalf("bytes whose evidence is invalid were sent %d times", len(node.sent))
	}
}

// A case escalated on any code no longer owns the payout: its exact bytes go out while the nonce is ours.
func TestAnEscalatedPayoutOnAnyCodeIsSentAgainOnceTheNodeTakesIt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		node func(*types.Transaction) *fakeOutboundNode
		sent int
	}{
		"the node takes it": {sent: 1, node: func(signed *types.Transaction) *fakeOutboundNode {
			node := evictionNode(signed)
			node.header = underCap(signed)
			return node
		}},
		"the fee is above the cap": {node: func(signed *types.Transaction) *fakeOutboundNode {
			return underpricedNode(signed, 1)
		}},
		"another transaction took the nonce": {node: func(signed *types.Transaction) *fakeOutboundNode {
			node := evictionNode(signed)
			node.header, node.canonicalNonce = underCap(signed), signed.Nonce()+1
			return node
		}},
		"the node still holds it": {node: func(signed *types.Transaction) *fakeOutboundNode {
			node := evictionNode(signed)
			node.header, node.found, node.pending = underCap(signed), signed, true
			return node
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedReconciliationFixture(t)
			escalateByRefusedResends(t, fixture)
			signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
			node := tc.node(signed)
			asRuntime(t, fixture.preparationFixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) {
					if err := worker.ReconcileNext(t.Context()); err != nil {
						t.Fatalf("reconcile: %v", err)
					}
				})
			if len(node.sent) != tc.sent {
				t.Fatalf("sent %d times, want %d", len(node.sent), tc.sent)
			}
			for _, wire := range node.sent {
				if !bytes.Equal(wire, fixture.prepared.SignedTransactionBytes()) {
					t.Fatal("the resend was not the persisted bytes")
				}
			}
			if state := loadSpikeCase(t, fixture); state.Status != "operator_attention" {
				t.Fatalf("the escalated case is %+v", state)
			}
			if cases := loadPayoutFlags(t, fixture.db, fixture.prepared.WithdrawalID); len(cases) != 1 {
				t.Fatalf("an escalated payout was flagged: %+v", cases)
			}
		})
	}
}
