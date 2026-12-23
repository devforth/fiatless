package evmoutbound

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A microsecond retry delay lets one test walk a case through its whole attempt budget.
func recoveryWorker(t *testing.T, store *Store, networkID uuid.UUID, node NodeRPC) *Worker {
	t.Helper()
	worker, err := newWorker(store, "evm-recovery-worker", 2*time.Minute, time.Microsecond,
		map[uuid.UUID]Network{networkID: {
			Provider: preparationProviderID, Node: node,
			Signer: testWallet(t, strings.Repeat("1", 64)), Policy: testOutboundPolicy(),
		}})
	if err != nil {
		t.Fatalf("new recovery worker: %v", err)
	}
	return worker
}

// escalateByRefusedResends spends every attempt on a node that answers but refuses the resend, and says so.
func escalateByRefusedResends(t *testing.T, fixture reconciliationFixture) {
	t.Helper()
	signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	node := evictionNode(signed)
	node.header, node.sendErr = underCap(signed), errors.New("node refused the transaction")
	worker := recoveryWorker(t, fixture.store, fixture.blockchainID, node)
	for tick := 0; tick < 25 && withdrawalCaseStatus(t, fixture.db, fixture.caseID) != "operator_attention"; tick++ {
		if err := worker.reconcileClaimed(t.Context()); err != nil {
			t.Fatalf("tick %d over a refusing node: %v", tick, err)
		}
	}
	if state := loadSpikeCase(t, fixture); state.Status != "operator_attention" || state.LastSafeCode == nil ||
		*state.LastSafeCode != reconciliationSendFailedCode || state.AttemptCount != 20 || len(node.sent) != 20 {
		t.Fatalf("after twenty refused resends the case is %+v with %d sends, want it escalated", state,
			len(node.sent))
	}
}

// landWithdrawalTransaction stores the hash as the scanner would, in the given state.
func landWithdrawalTransaction(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, txHash, state string) {
	t.Helper()
	now := databaseTime(t, db)
	policyID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO confirmation_policies (
			id, blockchain_id, version, required_confirmation_count,
			created_by, change_reason, activated_at, created_at
		) VALUES (?, ?, 1, 1, 'recovery-test', 'recovery fixture', ?, ?)`,
		policyID, blockchainID, now.Add(-time.Minute), now.Add(-2*time.Minute))
	if state == "reverted" {
		testutil.MustExec(t, db, `
			INSERT INTO chain_transactions (
				id, blockchain_id, tx_hash, state, effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count,
				remaining_confirmation_count, progress_percent, reverted_at,
				confirmation_calculated_at, scanner_stale, created_at, updated_at
			) VALUES (?, ?, ?, 'reverted', ?, 1, 1, 0, 1, 0, now(), now(), false, now(), now())`,
			uuid.New(), blockchainID, txHash, policyID)
		return
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, required_position,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) SELECT ?, ?, ?, block.id, block.position, block.block_hash, ?, ?, 1, 1, 0, 1, 0, block.position, now(), false, now(), now()
		    FROM chain_blocks AS block
		   WHERE block.blockchain_id = ? AND block.status = 'canonical'
		   ORDER BY block.position DESC LIMIT 1`,
		uuid.New(), blockchainID, txHash, state, policyID, blockchainID)
}

// foreignHash differs from ours in its last digit only.
func foreignHash(hash string) string {
	last := byte('0')
	if hash[len(hash)-1] == '0' {
		last = '1'
	}
	return hash[:len(hash)-1] + string(last)
}

func withdrawalCaseStatus(t *testing.T, db *gorm.DB, caseID uuid.UUID) string {
	t.Helper()
	var status string
	if err := db.Raw(`SELECT status FROM outbound_reconciliation_cases WHERE id = ?`, caseID).
		Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	return status
}

type adoptedPayout struct {
	CaseStatus      string     `gorm:"column:case_status"`
	Resolution      *string    `gorm:"column:resolution_code"`
	ResolutionActor *string    `gorm:"column:resolution_actor_id"`
	Attention       *string    `gorm:"column:attention_reason_code"`
	AttentionAt     *time.Time `gorm:"column:attention_requested_at"`
	AuditActor      *string    `gorm:"column:audit_actor"`
	AttemptCount    int        `gorm:"column:attempt_count"`
	Withdrawal      string     `gorm:"column:withdrawal_status"`
	WithdrawalHash  *string    `gorm:"column:tx_hash"`
	Allocation      string     `gorm:"column:allocation_status"`
	ActiveHolds     int64      `gorm:"column:active_holds"`
}

func loadAdoptedPayout(t *testing.T, fixture reconciliationFixture) adoptedPayout {
	t.Helper()
	var state adoptedPayout
	if err := fixture.db.Raw(`
		SELECT reconciliation.status AS case_status, reconciliation.resolution_code,
		       reconciliation.resolution_actor_id, reconciliation.attention_reason_code,
		       reconciliation.attention_requested_at, reconciliation.attempt_count,
		       audit.actor_type || ':' || audit.actor_id AS audit_actor,
		       withdrawal.status AS withdrawal_status, withdrawal.tx_hash,
		       allocation.status AS allocation_status,
		       (SELECT count(*) FROM withdrawal_reservations AS hold
		         WHERE hold.withdrawal_id = withdrawal.id AND hold.status = 'active') AS active_holds
		  FROM outbound_reconciliation_cases AS reconciliation
		  JOIN withdrawals AS withdrawal ON withdrawal.id = reconciliation.withdrawal_id
		  JOIN evm_nonce_allocations AS allocation ON allocation.withdrawal_id = withdrawal.id
		  LEFT JOIN audit_events AS audit ON audit.id = reconciliation.resolution_audit_event_id
		 WHERE reconciliation.id = ?`, fixture.caseID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func TestAnEscalatedEVMWithdrawalCaseAdoptsItsLandedTransaction(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	escalateByRefusedResends(t, fixture)
	before := loadAdoptedPayout(t, fixture)

	landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, fixture.prepared.TxHash, "detected")
	node := &fakeOutboundNode{nonce: 8, gasPrice: big.NewInt(1_000_000_000)}
	// As the role the lane runs as: the audited resolution writes a row the runtime must be granted.
	asRuntime(t, fixture.preparationFixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) {
			if err := worker.ReconcileNext(t.Context()); err != nil {
				t.Fatalf("reconcile an escalated payout that landed: %v", err)
			}
		})

	after := loadAdoptedPayout(t, fixture)
	if after.CaseStatus != "resolved" || after.Resolution == nil ||
		*after.Resolution != observedReconciliationResolutionCode ||
		after.Withdrawal != "broadcast" || after.WithdrawalHash == nil ||
		*after.WithdrawalHash != fixture.prepared.TxHash ||
		after.Allocation != "broadcast" || after.ActiveHolds != 2 {
		t.Fatalf("after the landing the payout is %+v, want broadcast on its hash with both holds", after)
	}
	if after.AuditActor == nil || *after.AuditActor != "worker:evm-treasury-worker" ||
		after.ResolutionActor == nil || *after.ResolutionActor != "evm-treasury-worker" {
		t.Fatalf("the escalated resolution names %v / %v, want the adopting worker audited",
			after.ResolutionActor, after.AuditActor)
	}
	if after.Attention == nil || before.Attention == nil || *after.Attention != *before.Attention ||
		after.AttentionAt == nil || !after.AttentionAt.Equal(*before.AttentionAt) ||
		after.AttemptCount != before.AttemptCount {
		t.Fatalf("the operator evidence moved: before %+v, after %+v", before, after)
	}
	if len(node.lookups) != 0 || len(node.sent) != 0 {
		t.Fatalf("adoption asked the node %d times and sent %d times, want neither",
			len(node.lookups), len(node.sent))
	}

	// And it settles like any broadcast payout.
	if _, err := fixture.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker"); err != nil {
		t.Fatalf("settle the adopted payout: %v", err)
	}
	if got := loadAdoptedPayout(t, fixture).Withdrawal; got != "confirming" {
		t.Fatalf("the adopted payout is %s after settlement's first pass, want confirming", got)
	}
}

// closeCaseByHand is the runbook's ResolveCase, run as the role the console's door runs as.
func closeCaseByHand(t *testing.T, fixture reconciliationFixture, outcome string) {
	t.Helper()
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, err := ops.ResolveCase(t.Context(), runtime, ops.ResolveCaseRequest{
			CaseID: fixture.caseID, Outcome: outcome, Code: "operator_checked_on_chain",
			Operator: "owner@example.test", Reason: "checked the treasury on a second source",
		}); err != nil {
			t.Fatalf("ResolveCase %s: %v", outcome, err)
		}
	})
}

// ResolveCase closes the case, not the payout: its exact bytes landing later still settle it.
func TestAPayoutWhoseCaseWasClosedByHandSettlesWhenItsBytesLand(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{ops.CaseResolved, ops.CaseCancelled} {
		t.Run(outcome, func(t *testing.T) {
			fixture := seedReconciliationFixture(t)
			escalateByRefusedResends(t, fixture)
			closeCaseByHand(t, fixture, outcome)
			landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, fixture.prepared.TxHash, "detected")
			node := &fakeOutboundNode{nonce: 8, gasPrice: big.NewInt(1_000_000_000)}
			asRuntime(t, fixture.preparationFixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) {
					if err := worker.ReconcileNext(t.Context()); err != nil {
						t.Fatalf("reconcile a closed payout that landed: %v", err)
					}
				})
			after := loadAdoptedPayout(t, fixture)
			if after.CaseStatus != outcome || after.Withdrawal != "broadcast" || after.WithdrawalHash == nil ||
				*after.WithdrawalHash != fixture.prepared.TxHash || after.Allocation != "broadcast" ||
				after.ActiveHolds != 2 {
				t.Fatalf("after the landing the payout is %+v, want broadcast on its hash with both holds", after)
			}
			if len(node.lookups) != 0 || len(node.sent) != 0 {
				t.Fatalf("adoption asked the node %d times and sent %d times", len(node.lookups), len(node.sent))
			}
			if _, err := fixture.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker"); err != nil {
				t.Fatalf("settle the adopted payout: %v", err)
			}
			if got := loadAdoptedPayout(t, fixture).Withdrawal; got != "confirming" {
				t.Fatalf("the adopted payout is %s after settlement's first pass, want confirming", got)
			}
		})
	}
}

// Closed by hand before anything landed: nothing else sends the payout, so the lane does while its nonce is ours.
func TestAPayoutWhoseCaseWasClosedByHandIsSentAgainUntilItLands(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	escalateByRefusedResends(t, fixture)
	closeCaseByHand(t, fixture, ops.CaseResolved)
	signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	node := evictionNode(signed)
	node.header = underCap(signed)
	asRuntime(t, fixture.preparationFixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) {
			if err := worker.ReconcileNext(t.Context()); err != nil {
				t.Fatalf("reconcile a closed payout: %v", err)
			}
		})
	if len(node.sent) != 1 || !bytes.Equal(node.sent[0], fixture.prepared.SignedTransactionBytes()) {
		t.Fatalf("sent %d times, want the exact persisted bytes once", len(node.sent))
	}
	if state := loadPayoutLane(t, fixture.db, fixture.prepared.WithdrawalID); state.Withdrawal != "signing" ||
		state.Allocation != "reconciliation_required" || state.ActiveHolds != 2 {
		t.Fatalf("a resend moved the payout: %+v", state)
	}
}

// The node may have pruned the transaction; the scanner has not.
func TestALandedEVMWithdrawalIsAdoptedWithoutAskingTheNode(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, fixture.prepared.TxHash, "detected")
	node := &fakeOutboundNode{nonce: 8, gasPrice: big.NewInt(1_000_000_000)}

	if err := recoveryWorker(t, fixture.store, fixture.blockchainID, node).
		ReconcileNext(t.Context()); err != nil {
		t.Fatalf("reconcile a landed payout: %v", err)
	}
	state := loadAdoptedPayout(t, fixture)
	if state.CaseStatus != "resolved" || state.Withdrawal != "broadcast" ||
		state.Allocation != "broadcast" || state.ActiveHolds != 2 || state.AuditActor != nil ||
		state.Resolution == nil || *state.Resolution != observedReconciliationResolutionCode ||
		state.ResolutionActor == nil || *state.ResolutionActor != "evm-recovery-worker" {
		t.Fatalf("the landed payout is %+v, want broadcast with its case resolved by the lane as observed, unaudited", state)
	}
	if len(node.lookups) != 0 || len(node.sent) != 0 {
		t.Fatal("a landed payout was looked up or sent")
	}
}

func TestAnEVMWithdrawalIsNeverAdoptedOnAnythingButItsExactLanding(t *testing.T) {
	t.Parallel()
	for name, land := range map[string]func(*testing.T, reconciliationFixture){
		"reverted": func(t *testing.T, fixture reconciliationFixture) {
			landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, fixture.prepared.TxHash, "reverted")
		},
		"foreign": func(t *testing.T, fixture reconciliationFixture) {
			landWithdrawalTransaction(t, fixture.db, fixture.blockchainID,
				foreignHash(fixture.prepared.TxHash), "detected")
		},
	} {
		for _, escalated := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/escalated=%t", name, escalated), func(t *testing.T) {
				fixture := seedReconciliationFixture(t)
				if escalated {
					escalateByRefusedResends(t, fixture)
				}
				land(t, fixture)
				worker := recoveryWorker(t, fixture.store, fixture.blockchainID,
					&fakeOutboundNode{nonce: 8, gasPrice: big.NewInt(1_000_000_000)})
				if err := worker.ReconcileNext(t.Context()); err != nil {
					t.Fatalf("reconcile: %v", err)
				}
				state := loadAdoptedPayout(t, fixture)
				if state.CaseStatus == "resolved" || state.Withdrawal != "signing" ||
					state.Allocation != "reconciliation_required" || state.ActiveHolds != 2 {
					t.Fatalf("a %s landing moved the payout: %+v", name, state)
				}
			})
		}
	}
}

// Evidence that cannot say what landed stays with the operator, and the lane stays healthy.
func TestAnEscalatedWithdrawalWithInvalidEvidenceIsLeftToTheOperator(t *testing.T) {
	t.Parallel()
	fixture := seedRecoveryPreparedFixture(t, recoveryTestLease)
	setRecoveryTrigger(t, fixture.db, "signed_transaction_intents_immutable", false)
	t.Cleanup(func() {
		setRecoveryTrigger(t, fixture.db, "signed_transaction_intents_immutable", true)
	})
	testutil.MustExec(t, fixture.db, `
		UPDATE signed_transaction_intents SET signed_transaction_bytes = ?, signed_transaction_sha256 = ?
		 WHERE id = ?`, []byte("not the signed bytes"), make([]byte, 32),
		fixture.prepared.SignedTransactionIntentID)
	setRecoveryTrigger(t, fixture.db, "signed_transaction_intents_immutable", true)
	waitForRecoveryLeaseExpiry(t, fixture.db, fixture.prepared.WithdrawalID)
	if err := fixture.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "recovery-worker"); err != nil {
		t.Fatalf("recover the corrupted attempt: %v", err)
	}
	landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, fixture.prepared.TxHash, "detected")

	worker := recoveryWorker(t, fixture.store, fixture.blockchainID,
		&fakeOutboundNode{nonce: 8, gasPrice: big.NewInt(1_000_000_000)})
	if err := worker.ReconcileNext(t.Context()); err != nil {
		t.Fatalf("an unadoptable case failed the lane: %v", err)
	}
	var status string
	if err := fixture.db.Raw(`
		SELECT status FROM outbound_reconciliation_cases WHERE withdrawal_id = ?`,
		fixture.prepared.WithdrawalID).Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	if status != "operator_attention" {
		t.Fatalf("the invalid-evidence case is %s, want it left in operator_attention", status)
	}
}

// The schema pins the escalated exit: an audited resolution, the attention evidence untouched.
func TestAnEscalatedWithdrawalCaseResolvesOnlyWithAnAuditEvent(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	escalateByRefusedResends(t, fixture)
	err := fixture.db.Exec(`
		UPDATE outbound_reconciliation_cases
		   SET status = 'resolved', resolution_code = 'transaction_observed',
		       resolution_actor_id = 'hand', resolved_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ?`, fixture.caseID).Error
	if err == nil || !strings.Contains(err.Error(), "operator reconciliation resolution requires an audit event") {
		t.Fatalf("an unaudited escalated resolution = %v, want the audit refusal", err)
	}
}
