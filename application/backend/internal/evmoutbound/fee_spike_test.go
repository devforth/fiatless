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
	"gorm.io/gorm"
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
			for tick := range 25 {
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
	assertWorkerResolved(t, fixture, reconciliationRebroadcastResolutionCode)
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
	for tick := range 3 {
		if err := worker.ReconcileNext(t.Context()); err != nil {
			t.Fatalf("spike tick %d: %v", tick, err)
		}
	}
	if state := loadSpikeCase(t, fixture); state.Status != "retry" || state.AttemptCount != 19 ||
		state.LastSafeCode == nil || *state.LastSafeCode != feeBelowBaseCode {
		t.Fatalf("a spike on the last attempt left the case %+v, want a retry still at 19", state)
	}
}

// By the numbers: a case's attempt comes back only by one, as its running claim goes back to retry. Which claims get it
// back is Go's choice, so any code is admitted.
func TestTheSchemaRefundsAReconciliationClaimOnlyByOneAsItRetries(t *testing.T) {
	t.Parallel()
	const (
		retry = `
			UPDATE outbound_reconciliation_cases
			   SET status = 'retry', attempt_count = attempt_count - ?,
			       next_attempt_at = clock_timestamp() + interval '1 hour',
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       last_safe_error_code = 'refund_probe', last_error_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ?`
		escalate = `
			UPDATE outbound_reconciliation_cases
			   SET status = 'operator_attention', attempt_count = attempt_count - ?, next_attempt_at = NULL,
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
			       attention_reason_code = 'refund_probe', attention_requested_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ?`
		refusal = "reconciliation attempt count may change only on a fenced claim or exact no-send deferral"
	)
	for name, tc := range map[string]struct {
		statement string
		refund    int
		// The claim went back to retry, its attempt spent, before the statement.
		returned, admitted bool
	}{
		"a claim given its attempt back":  {statement: retry, refund: 1, admitted: true},
		"a claim that spent its attempt":  {statement: retry, admitted: true},
		"two attempts at once":            {statement: retry, refund: 2},
		"an attempt more than claimed":    {statement: retry, refund: -1},
		"a case already waiting to retry": {statement: retry, refund: 1, returned: true},
		"a claim escalated instead":       {statement: escalate, refund: 1},
		"an escalation that spends":       {statement: escalate, admitted: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := seedReconciliationFixture(t)
			claims := 2
			for claim := 1; claim <= claims; claim++ {
				lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "refund-probe", time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				if claim == claims && !tc.returned {
					break
				}
				if err := fixture.store.RetryReconciliation(t.Context(), lease, 0, reconciliationSendFailedCode); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				err = runtime.Exec(tc.statement, tc.refund, fixture.caseID).Error
			})
			if !tc.admitted {
				testutil.RequireRefusal(t, err, "23514", refusal, name)
				return
			}
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			if state := loadSpikeCase(t, fixture); state.AttemptCount != claims-tc.refund || state.Fence != int64(claims) {
				t.Fatalf("the case is %+v, want %d attempts and the fence kept", state, claims-tc.refund)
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
					for tick := range 25 {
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
			assertWorkerResolved(t, fixture, reconciliationRebroadcastResolutionCode)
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
			for tick := range 2 {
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
			// Nothing moves until the bytes land: the send, its twenty refused resends, and no attempt for this one.
			if state := loadPayoutLane(t, fixture.db, fixture.prepared.WithdrawalID); state.Withdrawal != "signing" ||
				state.Allocation != "reconciliation_required" || state.ActiveHolds != 2 || state.Attempts != 21 {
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
