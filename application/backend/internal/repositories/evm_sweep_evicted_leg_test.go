package repositories_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"gorm.io/gorm"
)

// evictionFixture is an accepted leg the node has since forgotten, past the worker's grace.
func evictionFixture(t *testing.T) (preparedFixture, evmsweep.PreparedSweepAttempt, *types.Transaction) {
	t.Helper()
	fixture, prepared := seedBroadcastSweep(t)
	var signed types.Transaction
	if err := signed.UnmarshalBinary(prepared.SignedTransactionBytes()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	return fixture, prepared, &signed
}

func sweepAttempts(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) int64 {
	t.Helper()
	return sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_broadcast_attempts WHERE evm_sweep_leg_execution_id = ?`,
		prepared.ExecutionID)
}

func runReconciliation(worker *evmsweep.SweepWorker) error {
	for _, task := range worker.Tasks(evmsweep.SweepTaskConfig{
		Owner: "evm-recovery-worker", LeaseDuration: time.Minute,
		PlanningPageSize: 100, PollInterval: time.Minute,
	}) {
		if task.Name == "canonical-evm-sweep-reconciliation" {
			return task.Do(context.Background())
		}
	}
	return errors.New("the EVM sweep lane schedules no reconciliation task")
}

type evictedLeg struct {
	Execution  string `gorm:"column:execution_status"`
	Allocation string `gorm:"column:allocation_status"`
	Hold       string `gorm:"column:hold_status"`
	Item       string `gorm:"column:item_status"`
}

func loadEvictedLeg(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) evictedLeg {
	t.Helper()
	var state evictedLeg
	if err := fixture.db.Raw(`
		SELECT execution.status AS execution_status, allocation.status AS allocation_status,
		       reservation.status AS hold_status, item.status AS item_status
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.evm_sweep_leg_execution_id = execution.id
		  JOIN evm_sweep_fee_reservations AS reservation ON reservation.id = execution.fee_reservation_id
		  JOIN evm_sweep_items AS item ON item.id = execution.evm_sweep_item_id
		 WHERE execution.id = ?`, prepared.ExecutionID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func TestAnEvictedEVMSweepLegIsSentAgainByteForByte(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictionFixture(t)
	node := &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: signed.GasFeeCap()}

	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runReconciliation(newRecoveryWorker(t, runtime, fixture, node)); err != nil {
			t.Fatalf("reconcile an evicted leg: %v", err)
		}
	})
	if len(node.sent) != 1 || !bytes.Equal(node.sent[0], prepared.SignedTransactionBytes()) {
		t.Fatalf("sent %d times, want the exact persisted bytes once", len(node.sent))
	}
	// Read at the scanner's own block, and only if the node calls it canonical.
	if len(node.nonceReads) != 1 || node.nonceReads[0].BlockHash == nil ||
		*node.nonceReads[0].BlockHash != common.HexToHash(*fixture.block.BlockHash) ||
		!node.nonceReads[0].RequireCanonical {
		t.Fatalf("the nonce was read at %+v, want the checkpoint's block with requireCanonical", node.nonceReads)
	}
	if state := loadEvictedLeg(t, fixture, prepared); state.Execution != "broadcast" ||
		state.Allocation != "broadcast" || state.Hold != "active" {
		t.Fatalf("a rebroadcast changed the leg: %+v", state)
	}
	if got := sweepAttempts(t, fixture, prepared); got != 1 {
		t.Fatalf("%d attempts, want the original only: resending accepted bytes records nothing", got)
	}
}

func TestAnEVMSweepLegIsSentAgainOnlyWhenTheNodeLostIt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		node    func(*types.Transaction) *recoveryNode
		prepare func(*testing.T, preparedFixture, evmsweep.PreparedSweepAttempt)
		lookups int
		failing bool
	}{
		"the node still holds it": {
			node: func(signed *types.Transaction) *recoveryNode {
				return &recoveryNode{found: signed, canonicalNonce: signed.Nonce(), baseFee: signed.GasFeeCap()}
			},
			lookups: 1,
		},
		"its nonce is spent at the scanner's block": {
			node: func(signed *types.Transaction) *recoveryNode {
				return &recoveryNode{canonicalNonce: signed.Nonce() + 1, baseFee: signed.GasFeeCap()}
			},
			lookups: 1,
		},
		"the node cannot read the nonce there": {
			node: func(signed *types.Transaction) *recoveryNode {
				return &recoveryNode{nonceErr: errors.New("header not found"), baseFee: signed.GasFeeCap()}
			},
			lookups: 1, failing: true,
		},
		"it landed": {
			node: func(signed *types.Transaction) *recoveryNode {
				return &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: signed.GasFeeCap()}
			},
			prepare: func(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) {
				seedSweepCanonicalTransaction(t, fixture, prepared.TxHash, "detected")
			},
		},
		"the node cannot read the head": {
			node: func(signed *types.Transaction) *recoveryNode {
				return &recoveryNode{canonicalNonce: signed.Nonce(), headErr: errors.New("header not found")}
			},
			lookups: 1, failing: true,
		},
		"the node answers no head": {
			node: func(signed *types.Transaction) *recoveryNode {
				return &recoveryNode{canonicalNonce: signed.Nonce(), noHead: true}
			},
			lookups: 1, failing: true,
		},
		"the scanner is not healthy": {
			node: func(signed *types.Transaction) *recoveryNode {
				return &recoveryNode{canonicalNonce: signed.Nonce(), baseFee: signed.GasFeeCap()}
			},
			prepare: func(t *testing.T, fixture preparedFixture, _ evmsweep.PreparedSweepAttempt) {
				testutil.MustExec(t, fixture.db, `
					UPDATE chain_sync_checkpoints SET scanner_stale = TRUE WHERE id = ?`, fixture.checkpoint.ID)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared, signed := evictionFixture(t)
			if tc.prepare != nil {
				tc.prepare(t, fixture, prepared)
			}
			node := tc.node(signed)
			err := runReconciliation(newRecoveryWorker(t, fixture.db, fixture, node))
			if tc.failing != (err != nil) {
				t.Fatalf("reconciliation error = %v, want failing=%t", err, tc.failing)
			}
			if len(node.sent) != 0 || node.lookups != tc.lookups {
				t.Fatalf("sent %d, looked up %d; want no send and %d lookups",
					len(node.sent), node.lookups, tc.lookups)
			}
		})
	}
}

func TestARecentlyBroadcastEVMSweepLegIsNotAskedAbout(t *testing.T) {
	t.Parallel()
	fixture, _ := seedBroadcastSweep(t)
	node := &recoveryNode{}
	if err := runReconciliation(newRecoveryWorkerWithGrace(t, fixture.db, fixture, node, time.Hour)); err != nil {
		t.Fatal(err)
	}
	if node.lookups != 0 || len(node.nonceReads) != 0 {
		t.Fatalf("a leg inside its grace was asked about: %d lookups", node.lookups)
	}
}
