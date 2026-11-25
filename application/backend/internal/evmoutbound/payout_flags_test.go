package evmoutbound

import (
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const feeBelowBaseCode = "reconciliation_max_fee_below_base_fee"

type underpricedCase struct {
	Status       string  `gorm:"column:status"`
	Attention    *string `gorm:"column:attention_reason_code"`
	LastSafeCode *string `gorm:"column:last_safe_error_code"`
}

func loadUnderpricedCase(t *testing.T, fixture reconciliationFixture) underpricedCase {
	t.Helper()
	var state underpricedCase
	if err := fixture.db.Raw(`
		SELECT status, attention_reason_code, last_safe_error_code
		  FROM outbound_reconciliation_cases WHERE id = ?`, fixture.caseID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func underpricedNode(signed *types.Transaction, aboveCap int64) *fakeOutboundNode {
	return &fakeOutboundNode{
		nonce: signed.Nonce(), gasPrice: big.NewInt(1_000_000_000),
		header: &types.Header{Number: big.NewInt(1), BaseFee: new(big.Int).Add(signed.GasFeeCap(), big.NewInt(aboveCap))},
	}
}

func TestAnUnderpricedEVMWithdrawalIsNotSentAgainFromReconciliation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		aboveCap int64
		sent     int
	}{
		"base fee one above the cap": {aboveCap: 1},
		"base fee at the cap":        {aboveCap: 0, sent: 1},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedReconciliationFixture(t)
			signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
			node := underpricedNode(signed, tc.aboveCap)
			worker := recoveryWorker(t, fixture.store, fixture.blockchainID, node)
			// Keeps the resent payout inside the eviction grace for the rest of the tick.
			worker.retryDelay = time.Hour
			if err := worker.ReconcileNext(t.Context()); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if len(node.sent) != tc.sent {
				t.Fatalf("sent %d times, want %d", len(node.sent), tc.sent)
			}
			if tc.sent > 0 {
				return
			}
			if state := loadUnderpricedCase(t, fixture); state.Status != "retry" || state.LastSafeCode == nil ||
				*state.LastSafeCode != feeBelowBaseCode {
				t.Fatalf("an underpriced payout left the case %+v, want a retry naming the fee", state)
			}
		})
	}
}

// A fee that stays too low is back-pressure: the case keeps waiting, spends nothing and moves nothing.
func TestAnEVMWithdrawalThatStaysUnderpricedKeepsItsBudget(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	node := underpricedNode(signed, 1)
	worker := recoveryWorker(t, fixture.store, fixture.blockchainID, node)
	for tick := 0; tick < 25; tick++ {
		if err := worker.ReconcileNext(t.Context()); err != nil {
			t.Fatalf("tick %d: %v", tick, err)
		}
	}
	state := loadUnderpricedCase(t, fixture)
	if state.Status != "retry" || state.LastSafeCode == nil || *state.LastSafeCode != feeBelowBaseCode {
		t.Fatalf("after 25 ticks the case is %+v, want a retry naming the fee", state)
	}
	if payout := loadPayoutLane(t, fixture.db, fixture.prepared.WithdrawalID); payout.Withdrawal != "signing" ||
		payout.Allocation != "reconciliation_required" || payout.ActiveHolds != 2 || payout.Attempts != 1 ||
		len(node.sent) != 0 {
		t.Fatalf("an underpriced payout moved: %+v, sent %d", payout, len(node.sent))
	}
}

// Empty where the column is NULL.
type payoutFlag struct {
	Reason      string `gorm:"column:reason_code"`
	Status      string `gorm:"column:status"`
	Attention   string `gorm:"column:attention_reason_code"`
	LastSafe    string `gorm:"column:last_safe_error_code"`
	CreatedBy   string `gorm:"column:created_by"`
	Resolution  string `gorm:"column:resolution_code"`
	ResolvedBy  string `gorm:"column:resolution_actor_id"`
	AuditActor  string `gorm:"column:audit_actor"`
	AttemptLink string `gorm:"column:broadcast_attempt_id"`
}

func loadPayoutFlags(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) []payoutFlag {
	t.Helper()
	var flags []payoutFlag
	if err := db.Raw(`
		SELECT reconciliation.reason_code, reconciliation.status,
		       COALESCE(reconciliation.attention_reason_code, '') AS attention_reason_code,
		       COALESCE(reconciliation.last_safe_error_code, '') AS last_safe_error_code,
		       reconciliation.created_by,
		       COALESCE(reconciliation.resolution_code, '') AS resolution_code,
		       COALESCE(reconciliation.resolution_actor_id, '') AS resolution_actor_id,
		       COALESCE(reconciliation.broadcast_attempt_id::text, '') AS broadcast_attempt_id,
		       COALESCE(audit.actor_type || ':' || audit.actor_id, '') AS audit_actor
		  FROM outbound_reconciliation_cases AS reconciliation
		  LEFT JOIN audit_events AS audit ON audit.id = reconciliation.resolution_audit_event_id
		 WHERE reconciliation.withdrawal_id = ?
		 ORDER BY reconciliation.generation`, withdrawalID).Scan(&flags).Error; err != nil {
		t.Fatal(err)
	}
	return flags
}

func TestABroadcastEVMWithdrawalBelowTheBaseFeeIsFlaggedNotSent(t *testing.T) {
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
			fixture, prepared, signed := evictedPayoutFixture(t)
			node := evictionNode(signed)
			node.header.BaseFee = new(big.Int).Add(signed.GasFeeCap(), big.NewInt(tc.above))
			if tc.held {
				node.found, node.pending = signed, true
			}
			// Twice, as the runtime role: a second tick finds the flag and opens nothing.
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
				worker.retryDelay = time.Microsecond
				for tick := 0; tick < 2; tick++ {
					if err := worker.ReconcileNext(t.Context()); err != nil {
						t.Fatalf("tick %d: %v", tick, err)
					}
				}
			})
			if len(node.sent) != tc.sent*2 {
				t.Fatalf("sent %d times over two ticks, want %d", len(node.sent), tc.sent*2)
			}
			flags := loadPayoutFlags(t, fixture.db, prepared.WithdrawalID)
			if len(flags) != tc.flags {
				t.Fatalf("%d cases, want %d: %+v", len(flags), tc.flags, flags)
			}
			if tc.flags > 0 {
				flag := flags[0]
				if flag.Reason != "max_fee_below_base_fee" || flag.Status != "operator_attention" ||
					flag.Attention != "max_fee_below_base_fee" || flag.LastSafe != "max_fee_below_base_fee" ||
					flag.CreatedBy != "evm-treasury-worker" || flag.AttemptLink != "" {
					t.Fatalf("the flag is %+v", flag)
				}
			}
			if state := loadPayoutLane(t, fixture.db, prepared.WithdrawalID); state.Withdrawal != "broadcast" ||
				state.Allocation != "broadcast" || state.ActiveHolds != 2 || state.Attempts != 1 {
				t.Fatalf("flagging moved the payout: %+v", state)
			}
		})
	}
}

// Its nonce taken at a block the scanner holds without our hash: another transaction consumed it.
func TestAnEVMWithdrawalWhoseNonceWentElsewhereIsFlaggedNotReleased(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictedPayoutFixture(t)
	node := evictionNode(signed)
	node.canonicalNonce = signed.Nonce() + 1
	// Twice, as the runtime role: a second tick finds the flag and opens nothing.
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		worker.retryDelay = time.Microsecond
		for tick := 0; tick < 2; tick++ {
			if err := worker.ReconcileNext(t.Context()); err != nil {
				t.Fatalf("tick %d: %v", tick, err)
			}
		}
	})
	flags := loadPayoutFlags(t, fixture.db, prepared.WithdrawalID)
	if len(flags) != 1 || flags[0].Reason != "nonce_consumed_elsewhere" || flags[0].Status != "operator_attention" ||
		flags[0].Attention != "nonce_consumed_elsewhere" || len(node.sent) != 0 {
		t.Fatalf("flags %+v, sent %d; want one consumed-nonce flag and no send", flags, len(node.sent))
	}
	// Nothing is released and the lane stays held: an operator decides.
	if state := loadPayoutLane(t, fixture.db, prepared.WithdrawalID); state.Withdrawal != "broadcast" ||
		state.Allocation != "broadcast" || state.ActiveHolds != 2 {
		t.Fatalf("the flagged payout moved: %+v", state)
	}
}

// Stuck below the base fee, then its nonce went elsewhere: each is its own flag.
func TestAnEVMWithdrawalCarriesAFlagForEachReason(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictedPayoutFixture(t)
	node := evictionNode(signed)
	node.header.BaseFee = new(big.Int).Add(signed.GasFeeCap(), big.NewInt(1))
	node.found, node.pending = signed, true
	worker := recoveryWorker(t, fixture.store, fixture.blockchainID, node)
	if err := worker.ReconcileNext(t.Context()); err != nil {
		t.Fatal(err)
	}
	node.found, node.canonicalNonce = nil, signed.Nonce()+1
	if err := worker.ReconcileNext(t.Context()); err != nil {
		t.Fatal(err)
	}
	flags := loadPayoutFlags(t, fixture.db, prepared.WithdrawalID)
	if len(flags) != 2 || flags[0].Reason != "max_fee_below_base_fee" || flags[1].Reason != "nonce_consumed_elsewhere" {
		t.Fatalf("flags %+v, want the fee flag and then the consumed-nonce flag", flags)
	}
}

// A mined transaction is not a stuck one.
func TestAMinedEVMWithdrawalIsNeverFlagged(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictedPayoutFixture(t)
	node := evictionNode(signed)
	node.header.BaseFee = new(big.Int).Add(signed.GasFeeCap(), big.NewInt(1))
	node.found, node.pending = signed, false
	if err := recoveryWorker(t, fixture.store, fixture.blockchainID, node).ReconcileNext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if flags := loadPayoutFlags(t, fixture.db, prepared.WithdrawalID); len(flags) != 0 || len(node.sent) != 0 ||
		len(node.nonceReads) != 0 {
		t.Fatalf("flagged %+v, sent %d, read the nonce %d times; want none", flags, len(node.sent), len(node.nonceReads))
	}
}

func TestAFlaggedEVMWithdrawalClosesItsFlagOnceItLands(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		state  string
		closed bool
		reason string
	}{
		"underpriced, then it landed":      {state: "detected", closed: true, reason: "max_fee_below_base_fee"},
		"consumed, then it landed":         {state: "detected", closed: true, reason: "nonce_consumed_elsewhere"},
		"underpriced, a reorg reverted it": {state: "reverted", reason: "max_fee_below_base_fee"},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared, signed := evictedPayoutFixture(t)
			node := evictionNode(signed)
			node.header.BaseFee = new(big.Int).Add(signed.GasFeeCap(), big.NewInt(1))
			if tc.reason == "nonce_consumed_elsewhere" {
				node.canonicalNonce = signed.Nonce() + 1
			}
			if err := recoveryWorker(t, fixture.store, fixture.blockchainID, node).
				ReconcileNext(t.Context()); err != nil {
				t.Fatal(err)
			}
			landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, prepared.TxHash, tc.state)
			// Settlement does not wait on the flag.
			if _, err := fixture.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker"); tc.closed && err != nil {
				t.Fatalf("settle the flagged payout: %v", err)
			}
			// As the runtime role: closing writes an audit row the runtime must be granted.
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
				if err := worker.ReconcileNext(t.Context()); err != nil {
					t.Fatal(err)
				}
			})
			flags := loadPayoutFlags(t, fixture.db, prepared.WithdrawalID)
			if len(flags) != 1 {
				t.Fatalf("%d cases, want the one flag", len(flags))
			}
			flag := flags[0]
			if flag.Reason != tc.reason {
				t.Fatalf("the flag says %s, want %s", flag.Reason, tc.reason)
			}
			if !tc.closed {
				if flag.Status != "operator_attention" {
					t.Fatalf("a reverted landing closed the flag: %+v", flag)
				}
				return
			}
			if flag.Status != "resolved" || flag.Resolution != observedReconciliationResolutionCode ||
				flag.ResolvedBy != "evm-treasury-worker" || flag.AuditActor != "worker:evm-treasury-worker" ||
				flag.Attention != tc.reason {
				t.Fatalf("the landed flag is %+v, want it closed by the worker, audited, its reason kept", flag)
			}
			if state := loadPayoutLane(t, fixture.db, prepared.WithdrawalID); state.Withdrawal != "confirming" ||
				state.ActiveHolds != 2 {
				t.Fatalf("the flagged payout is %+v, want it confirming like any other", state)
			}
		})
	}
}
