package evmoutbound

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestWorkerReconcileNextResolvesExactObservedTransactionWithoutSend(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	observed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	node := &fakeOutboundNode{
		nonce: 7, gasPrice: big.NewInt(1_000_000_000), found: observed, pending: true,
	}

	if err := nativeWorker(t, fixture.preparationFixture, node).ReconcileNext(t.Context()); err != nil {
		t.Fatalf("reconcile observed transaction: %v", err)
	}
	if len(node.lookups) != 1 || node.lookups[0].Hex() != fixture.prepared.TxHash {
		t.Fatalf("transaction lookups = %v", node.lookups)
	}
	if len(node.sent) != 0 {
		t.Fatal("observed transaction was rebroadcast")
	}
	assertWorkerResolved(t, fixture, observedReconciliationResolutionCode)
	if attempts := count(t, fixture.preparationFixture, &testutil.OutboundBroadcastAttempt{},
		"withdrawal_id = ?", fixture.prepared.WithdrawalID); attempts != 1 {
		t.Fatalf("broadcast attempts after observed resolution = %d, want original attempt only", attempts)
	}
}

func TestWorkerReconcileNextRebroadcastsOnlyExactPersistedBytes(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	node := &fakeOutboundNode{nonce: 7, gasPrice: big.NewInt(1_000_000_000)}

	if err := nativeWorker(t, fixture.preparationFixture, node).ReconcileNext(t.Context()); err != nil {
		t.Fatalf("reconcile missing transaction: %v", err)
	}
	if len(node.sent) != 1 ||
		!bytes.Equal(node.sent[0], fixture.prepared.SignedTransactionBytes()) {
		t.Fatal("reconciliation did not send the exact immutable transaction bytes once")
	}
	assertWorkerResolved(t, fixture, reconciliationRebroadcastResolutionCode)
	if attempts := count(t, fixture.preparationFixture, &testutil.OutboundBroadcastAttempt{},
		"withdrawal_id = ?", fixture.prepared.WithdrawalID); attempts != 2 {
		t.Fatalf("broadcast attempts after exact rebroadcast = %d, want original plus reconciliation", attempts)
	}
}

// The claim read the scanner; the exact bytes go out though it falls behind before the send.
func TestWorkerReconcileNextRebroadcastsAfterCheckpointFence(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	node := &checkpointFencingNode{
		fakeOutboundNode: &fakeOutboundNode{nonce: 7, gasPrice: big.NewInt(1_000_000_000)},
		db:               fixture.db, blockchainID: fixture.preparationFixture.blockchainID,
	}

	if err := nativeWorker(t, fixture.preparationFixture, node).ReconcileNext(t.Context()); err != nil {
		t.Fatalf("reconcile checkpoint-fenced transaction: %v", err)
	}
	if node.fenceErr != nil {
		t.Fatalf("persist reconciliation checkpoint fence: %v", node.fenceErr)
	}
	if len(node.sent) != 1 || !bytes.Equal(node.sent[0], fixture.prepared.SignedTransactionBytes()) {
		t.Fatalf("reconciliation sent %d times after the fence, want the exact bytes once", len(node.sent))
	}
	assertWorkerResolved(t, fixture, reconciliationRebroadcastResolutionCode)
}

// The row an earlier release left for a first send it had refused unsent: the bytes go out as any case's do.
func TestAFirstSendAnEarlierReleaseDeferredGoesOut(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedPreparedReconciliationBase(t)
	code, now := "canonical_send_deferred", databaseTime(t, fixture.db)
	const deferred = `{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"canonical_send_deferred"}`
	var caseID uuid.UUID
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		id, appended := insertAttemptReconciliationCase(tx, prepared.BroadcastAttemptID,
			prepared.SignedTransactionIntentID, prepared.WithdrawalID, fixture.blockchainID,
			"canonical_admission_deferred", code, deferred, "earlier-release", now)
		caseID = id
		return errors.Join(appended.Error,
			closeInitialBroadcastAttempt(tx, prepared, "rejected", nil, &code, deferred, now).Error,
			requireNonceReconciliation(tx, prepared.NonceAllocationID, prepared.NonceStateID, prepared.WithdrawalID,
				prepared.AllocationFencingToken, now).Error)
	}); err != nil {
		t.Fatal(err)
	}
	node := &fakeOutboundNode{nonce: 7, gasPrice: big.NewInt(1_000_000_000)}
	if err := nativeWorker(t, fixture, node).ReconcileNext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(node.sent) != 1 || !bytes.Equal(node.sent[0], prepared.SignedTransactionBytes()) {
		t.Fatalf("the deferred payout was sent %d times, want its exact bytes once", len(node.sent))
	}
	assertWorkerResolved(t, reconciliationFixture{preparationFixture: fixture, prepared: prepared, caseID: caseID},
		reconciliationRebroadcastResolutionCode)
}

func TestWorkerReconcileNextNeverSendsWhenOutcomeCannotBeClassified(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		node     func(*testing.T, reconciliationFixture) *fakeOutboundNode
		wantCode string
		spent    string // the case's attempts after the pass: one the node did not answer costs none
	}{
		{
			name: "provider lookup failure",
			node: func(*testing.T, reconciliationFixture) *fakeOutboundNode {
				return &fakeOutboundNode{
					nonce: 7, gasPrice: big.NewInt(1_000_000_000), lookupErr: errors.New("provider timeout"),
				}
			},
			wantCode: reconciliationLookupFailedCode, spent: "0",
		},
		{
			name: "nonce advanced",
			node: func(*testing.T, reconciliationFixture) *fakeOutboundNode {
				return &fakeOutboundNode{nonce: 8, gasPrice: big.NewInt(1_000_000_000)}
			},
			wantCode: reconciliationNonceAdvancedCode, spent: "1",
		},
		{
			name: "head unreadable",
			node: func(*testing.T, reconciliationFixture) *fakeOutboundNode {
				return &fakeOutboundNode{
					nonce: 7, gasPrice: big.NewInt(1_000_000_000), headerErr: errors.New("header not found"),
				}
			},
			wantCode: reconciliationLookupFailedCode, spent: "0",
		},
		{
			name: "no head",
			node: func(*testing.T, reconciliationFixture) *fakeOutboundNode {
				return &fakeOutboundNode{nonce: 7, gasPrice: big.NewInt(1_000_000_000), noHeader: true}
			},
			wantCode: reconciliationLookupFailedCode, spent: "0",
		},
		{
			name: "observed bytes mismatch",
			node: func(_ *testing.T, _ reconciliationFixture) *fakeOutboundNode {
				return &fakeOutboundNode{
					nonce: 7, gasPrice: big.NewInt(1_000_000_000),
					found: types.NewTx(&types.LegacyTx{
						Nonce: 99, GasPrice: big.NewInt(1), Gas: 21_000, Value: big.NewInt(1),
					}),
				}
			},
			wantCode: reconciliationObservedMismatchCode, spent: "1",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedReconciliationFixture(t)
			node := test.node(t, fixture)
			if err := nativeWorker(t, fixture.preparationFixture, node).ReconcileNext(t.Context()); err != nil {
				t.Fatalf("reconcile unclassified outcome: %v", err)
			}
			if len(node.sent) != 0 {
				t.Fatal("unclassified outcome reached network send")
			}
			assertWorkerRetryCode(t, fixture, test.wantCode)
			requirePayoutRows(t, fixture.db, fixture.prepared.WithdrawalID, "after the pass",
				map[string]string{"case.attempt_count": test.spent})
			if attempts := count(t, fixture.preparationFixture, &testutil.OutboundBroadcastAttempt{},
				"withdrawal_id = ?", fixture.prepared.WithdrawalID); attempts != 1 {
				t.Fatalf("broadcast attempts after unclassified outcome = %d, want original only", attempts)
			}
		})
	}
}

func TestWorkerReconcileNextPersistsAmbiguousExactRebroadcast(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	node := &fakeOutboundNode{
		nonce: 7, gasPrice: big.NewInt(1_000_000_000), sendErr: errors.New("send outcome unknown"),
	}

	if err := nativeWorker(t, fixture.preparationFixture, node).ReconcileNext(t.Context()); err != nil {
		t.Fatalf("reconcile ambiguous exact send: %v", err)
	}
	if len(node.sent) != 1 || !bytes.Equal(node.sent[0], fixture.prepared.SignedTransactionBytes()) {
		t.Fatal("ambiguous reconciliation did not preserve the exact attempted bytes")
	}
	assertWorkerRetryCode(t, fixture, reconciliationSendFailedCode)
	requirePayoutRows(t, fixture.db, fixture.prepared.WithdrawalID, "the ambiguous resend", map[string]string{
		"last.reconciliation_case_id": fixture.caseID.String(), "last.status": "ambiguous",
		"last.safe_error_code": reconciliationSendFailedCode,
	})
}

func TestNewWorkerWithConfigRejectsOwnerThatCannotReconcile(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	_, err := NewWorkerWithConfig(
		fixture.store,
		WorkerConfig{
			Owner: "https://user:password@rpc.invalid", LeaseDuration: 2 * defaultOutboundBroadcastTimeout,
			ObservationTimeout: time.Second, BroadcastTimeout: time.Second, RetryDelay: time.Second,
			ReorgDepth: testReorgDepth,
		},
		map[uuid.UUID]Network{
			fixture.blockchainID: {
				Provider: preparationProviderID,
				Node: &fakeOutboundNode{
					nonce: 7, gasPrice: big.NewInt(1_000_000_000),
				},
				Signer: testWallet(t, "1111111111111111111111111111111111111111111111111111111111111111"),
				Policy: testOutboundPolicy(),
			},
		},
	)
	if err == nil ||
		!strings.Contains(err.Error(), "invalid EVM withdrawal worker configuration") {
		t.Fatalf("an owner the reconciliation lease validator rejects gave %v, "+
			"want the worker-configuration refusal", err)
	}
}

func reconciliationTestTransaction(t *testing.T, wire []byte) *types.Transaction {
	t.Helper()
	var transaction types.Transaction
	if err := transaction.UnmarshalBinary(wire); err != nil {
		t.Fatalf("decode reconciliation transaction: %v", err)
	}
	return &transaction
}

type checkpointFencingNode struct {
	*fakeOutboundNode
	db           *gorm.DB
	blockchainID uuid.UUID
	fenceErr     error
}

func (n *checkpointFencingNode) PendingNonceAt(ctx context.Context, account common.Address) (uint64, error) {
	result := n.db.Model(&models.ChainSyncCheckpoint{}).
		Where("blockchain_id = ? AND stream = ?", n.blockchainID, "live:evm:canonical:v1").
		Updates(map[string]any{
			"scanner_stale": true, "scanner_lag": nil,
			"last_error": "reorg_projection_pending", "updated_at": gorm.Expr("clock_timestamp()"),
		})
	if result.Error != nil {
		n.fenceErr = result.Error
		return 0, result.Error
	}
	if result.RowsAffected != 1 {
		n.fenceErr = errors.New("checkpoint fencer updated no row")
		return 0, n.fenceErr
	}
	return n.fakeOutboundNode.PendingNonceAt(ctx, account)
}

func assertWorkerRetryCode(t *testing.T, fixture reconciliationFixture, wantCode string) {
	t.Helper()
	requirePayoutRows(t, fixture.db, fixture.prepared.WithdrawalID, "the case to retry", map[string]string{
		"case.id": fixture.caseID.String(), "case.status": "retry", "case.last_safe_error_code": wantCode,
	})
}

func assertWorkerResolved(t *testing.T, fixture reconciliationFixture, resolutionCode string) {
	t.Helper()
	requirePayoutRows(t, fixture.db, fixture.prepared.WithdrawalID, "the resolved case", map[string]string{
		"case.id": fixture.caseID.String(), "case.status": "resolved", "case.resolution_code": resolutionCode,
		"payout.status": "broadcast", "payout.tx_hash": fixture.prepared.TxHash,
	})
}
