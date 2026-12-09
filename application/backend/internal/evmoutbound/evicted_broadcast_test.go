package evmoutbound

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// evictedPayoutFixture is a real signed payout the node accepted and has since forgotten.
func evictedPayoutFixture(t *testing.T) (preparationFixture, PreparedSignedAttempt, *types.Transaction) {
	t.Helper()
	fixture, prepared := seedPreparedReconciliationBase(t)
	if err := fixture.store.AcceptBroadcast(t.Context(), prepared, prepared.TxHash); err != nil {
		t.Fatalf("accept the broadcast: %v", err)
	}
	return fixture, prepared, reconciliationTestTransaction(t, prepared.SignedTransactionBytes())
}

func evictionNode(signed *types.Transaction) *fakeOutboundNode {
	return &fakeOutboundNode{
		nonce: signed.Nonce(), gasPrice: big.NewInt(1_000_000_000), canonicalNonce: signed.Nonce(),
		header: &types.Header{Number: big.NewInt(1), BaseFee: signed.GasFeeCap()},
	}
}

type payoutLane struct {
	Withdrawal  string `gorm:"column:withdrawal_status"`
	Allocation  string `gorm:"column:allocation_status"`
	ActiveHolds int64  `gorm:"column:active_holds"`
	Attempts    int64  `gorm:"column:attempts"`
}

func loadPayoutLane(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) payoutLane {
	t.Helper()
	var state payoutLane
	if err := db.Raw(`
		SELECT withdrawal.status AS withdrawal_status, allocation.status AS allocation_status,
		       (SELECT count(*) FROM withdrawal_reservations AS hold
		         WHERE hold.withdrawal_id = withdrawal.id AND hold.status = 'active') AS active_holds,
		       (SELECT count(*) FROM outbound_broadcast_attempts AS attempt
		         WHERE attempt.withdrawal_id = withdrawal.id) AS attempts
		  FROM withdrawals AS withdrawal
		  JOIN evm_nonce_allocations AS allocation ON allocation.withdrawal_id = withdrawal.id
		 WHERE withdrawal.id = ?`, withdrawalID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func TestAnEvictedEVMWithdrawalIsSentAgainByteForByte(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictedPayoutFixture(t)
	second := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	networks := []uuid.UUID{fixture.blockchainID}
	if _, err := fixture.store.ClaimForNetworks(
		t.Context(), "evm-worker", 5*time.Minute, networks); !errors.Is(err, ErrNoWithdrawal) {
		t.Fatalf("claim behind an unlanded send = %v, want the lane held", err)
	}

	node := evictionNode(signed)
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		worker.retryDelay = time.Microsecond
		if err := worker.ReconcileNext(t.Context()); err != nil {
			t.Fatalf("reconcile an evicted payout: %v", err)
		}
	})
	if len(node.sent) != 1 || !bytes.Equal(node.sent[0], prepared.SignedTransactionBytes()) {
		t.Fatalf("sent %d times, want the exact persisted bytes once", len(node.sent))
	}
	// Read at the scanner's own block, and only if the node calls it canonical.
	if len(node.nonceReads) != 1 || node.nonceReads[0].BlockHash == nil ||
		*node.nonceReads[0].BlockHash != common.HexToHash("0x"+strings.Repeat("1", 64)) ||
		!node.nonceReads[0].RequireCanonical {
		t.Fatalf("the nonce was read at %+v, want the checkpoint's block with requireCanonical", node.nonceReads)
	}
	if state := loadPayoutLane(t, fixture.db, prepared.WithdrawalID); state.Withdrawal != "broadcast" ||
		state.Allocation != "broadcast" || state.ActiveHolds != 2 || state.Attempts != 1 {
		t.Fatalf("a rebroadcast changed the payout: %+v", state)
	}

	// Resending frees nothing: the lane is held until the bytes land and settle.
	if _, err := fixture.store.ClaimForNetworks(
		t.Context(), "evm-worker", 5*time.Minute, networks); !errors.Is(err, ErrNoWithdrawal) {
		t.Fatalf("claim behind a resent payout = %v, want the lane held", err)
	}
	if status := loadPayoutLane(t, fixture.db, prepared.WithdrawalID).Withdrawal; status != "broadcast" {
		t.Fatalf("the first payout is %s", status)
	}
	var queued string
	if err := fixture.db.Raw(`SELECT status FROM withdrawals WHERE id = ?`, second).Scan(&queued).Error; err != nil ||
		queued != "queued" {
		t.Fatalf("the second payout is %q (%v), want queued", queued, err)
	}
}

func TestAnEVMWithdrawalIsSentAgainOnlyWhenTheNodeLostIt(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		node    func(*types.Transaction) *fakeOutboundNode
		prepare func(*testing.T, preparationFixture, PreparedSignedAttempt)
		grace   time.Duration
		lookups int
		failing bool
	}{
		"the node still holds it": {
			node: func(signed *types.Transaction) *fakeOutboundNode {
				node := evictionNode(signed)
				node.found = signed
				return node
			},
			lookups: 1,
		},
		"its nonce is spent at the scanner's block": {
			node: func(signed *types.Transaction) *fakeOutboundNode {
				node := evictionNode(signed)
				node.canonicalNonce = signed.Nonce() + 1
				return node
			},
			lookups: 1,
		},
		"the node cannot read the nonce there": {
			node: func(signed *types.Transaction) *fakeOutboundNode {
				node := evictionNode(signed)
				node.nonceErr = errors.New("header not found")
				return node
			},
			lookups: 1, failing: true,
		},
		"it landed": {
			node: evictionNode,
			prepare: func(t *testing.T, fixture preparationFixture, prepared PreparedSignedAttempt) {
				landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, prepared.TxHash, "detected")
			},
		},
		"the scanner is not healthy": {
			node: evictionNode,
			prepare: func(t *testing.T, fixture preparationFixture, _ PreparedSignedAttempt) {
				testutil.MustExec(t, fixture.db, `
					UPDATE chain_sync_checkpoints SET scanner_stale = TRUE WHERE blockchain_id = ?`,
					fixture.blockchainID)
			},
		},
		"it was broadcast inside the grace": {node: evictionNode, grace: time.Hour},
		"the node cannot read the head": {
			node: func(signed *types.Transaction) *fakeOutboundNode {
				node := evictionNode(signed)
				node.headerErr = errors.New("header not found")
				return node
			},
			lookups: 1, failing: true,
		},
		"the node answers no head": {
			node: func(signed *types.Transaction) *fakeOutboundNode {
				node := evictionNode(signed)
				node.noHeader = true
				return node
			},
			lookups: 1, failing: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared, signed := evictedPayoutFixture(t)
			if tc.prepare != nil {
				tc.prepare(t, fixture, prepared)
			}
			node := tc.node(signed)
			worker := recoveryWorker(t, fixture.store, fixture.blockchainID, node)
			if tc.grace > 0 {
				worker.retryDelay = tc.grace
			}
			err := worker.ReconcileNext(t.Context())
			if tc.failing != (err != nil) {
				t.Fatalf("reconciliation error = %v, want failing=%t", err, tc.failing)
			}
			if len(node.sent) != 0 || len(node.lookups) != tc.lookups {
				t.Fatalf("sent %d, looked up %d; want no send and %d lookups",
					len(node.sent), len(node.lookups), tc.lookups)
			}
		})
	}
}
