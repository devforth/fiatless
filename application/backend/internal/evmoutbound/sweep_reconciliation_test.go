package evmoutbound

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/withdrawal"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// A sweep whose send went unanswered is the payout lane's reconciliation case: the exact bytes go out again only
// from its deposit address, the sender its row names, and never re-signed.
func TestAnUnansweredSweepSendIsResentByteForByteFromItsDepositAddress(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 31)
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	node := sweepNode(ether("2"), nil)
	node.sendErr = errors.New("rpc timeout")
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); state != "signing/1/-/1/1/-" {
		t.Fatalf("the unanswered sweep is %s, want it signing under its case", state)
	}

	node.sendErr = nil
	asRuntime(t, f.preparationFixture, map[uuid.UUID]NodeRPC{f.blockchainID: node}, func(worker *Worker) {
		if err := worker.ReconcileNext(t.Context()); err != nil {
			t.Fatalf("reconcile the sweep: %v", err)
		}
	})
	if len(node.sent) != 2 || !bytes.Equal(node.sent[1], node.sent[0]) {
		t.Fatalf("sent %d times, want the persisted bytes once more", len(node.sent))
	}
	if _, sender := decodeSent(t, node.sent[1]); sender != common.HexToAddress(source.address) {
		t.Fatalf("resent from %s, want the deposit address", sender.Hex())
	}
	if state := sweepState(t, f.db, sweepID); !strings.HasPrefix(state, "broadcast/1/") {
		t.Fatalf("the resent sweep is %s, want broadcast", state)
	}
}

// A broadcast sweep the node lost goes out again byte for byte while its deposit's nonce is free at the scanner's
// block: the evicted path reads the deposit address its nonce was allocated at.
func TestAnEvictedSweepIsSentAgainByteForByte(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 36)
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	node := sweepNode(ether("2"), nil)
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); !strings.HasPrefix(state, "broadcast/1/") {
		t.Fatalf("premise: the sweep is %s, want broadcast", state)
	}
	reconcilePayouts(t, f.preparationFixture, node, 1)
	if len(node.sent) != 2 || !bytes.Equal(node.sent[1], node.sent[0]) {
		t.Fatalf("sent %d times, want the lost sweep's bytes once more", len(node.sent))
	}
}

// A gap fill is the treasury's alone, signed with its key; the sweep instance holds none, so it leaves
// a requested fill to the treasury instance and its reconciliation goes on.
func TestTheSweepInstanceLeavesGapFillsToTheTreasury(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictedPayoutFixture(t)
	node := evictionNode(signed)
	node.nonce, node.canonicalNonce = 6, 6
	requested, err := opstest.FillNonceGap(t, fixture.db, prepared.WithdrawalID, 6)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := NewDepositKeys(&sweepWallets{blockchainID: fixture.blockchainID},
		keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, ""), 60)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewWorkerWithConfig(fixture.store, WorkerConfig{
		Owner: "evm-sweep-worker-09", LeaseDuration: 2 * time.Minute, ObservationTimeout: time.Minute,
		BroadcastTimeout: defaultOutboundBroadcastTimeout, RetryDelay: time.Microsecond, ReorgDepth: testReorgDepth,
		Sweeps: true,
	}, map[uuid.UUID]Network{fixture.blockchainID: {
		Provider: preparationProviderID, Node: node, DepositKeys: keys, Policy: testOutboundPolicy(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.ReconcileNext(t.Context()); err != nil {
		t.Fatalf("the sweep instance's reconciliation: %v", err)
	}
	if fill := loadGapFill(t, fixture.db, requested.ID); fill.Status != "requested" {
		t.Fatalf("the sweep instance moved the treasury's gap fill to %+v", fill)
	}
}

// A sweep whose nonce another transaction from its deposit address took (a leaked key) is proven as a payout's is, at
// the deposit's address, and failed through the same door, which releases its one hold.
func TestASweepWhoseNonceAnotherTransactionTookFailsThroughTheDoor(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 35)
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	node := sweepNode(ether("2"), nil)
	node.sendErr = errors.New("rpc timeout")
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	node.sendErr, node.nonce, node.canonicalNonce = nil, 1, 1
	reconcilePayouts(t, f.preparationFixture, node, 1)
	sinkProofs(t, f.db, f.blockchainID)
	var proven string
	if err := f.db.Raw(`SELECT address || '/' || nonce || '/' || account_nonce FROM evm_nonce_consumption_proofs
		WHERE blockchain_id = ?`, f.blockchainID).Scan(&proven).Error; err != nil || proven != source.lower()+"/0/1" {
		t.Fatalf("the sweep's nonce was proven as %q (%v), want nonce 0 taken at its deposit address", proven, err)
	}
	failed, err := opstest.Fail(t, f.db, sweepID)
	if err != nil || failed.Status != "failed" || failed.ReleasedHolds != 1 {
		t.Fatalf("the door answered %+v, %v; want the sweep failed with its one hold released", failed, err)
	}
	if state := sweepState(t, f.db, sweepID); !strings.HasPrefix(state, "failed/1/") ||
		!strings.HasSuffix(state, "/1/0/"+ops.OperatorFailedCode) {
		t.Fatalf("the failed sweep is %s, want no active hold", state)
	}
	var message string
	if err := f.db.Raw(`SELECT failure_message FROM withdrawals WHERE id = ?`, sweepID).Scan(&message).Error; err != nil ||
		strings.Contains(message, "payout") {
		t.Fatalf("the failed sweep says %q (%v), want nothing about a payout", message, err)
	}
}

// A sweep signed by a worker that stopped before sending is recovered as a payout is: its one fee hold is the
// evidence a sweep holds, so the case opens and nothing is released.
func TestAnExpiredPreparedSweepOpensItsCaseOverItsOneHold(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 32)
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	execution, err := f.store.claim(t.Context(), "evm-sweep-recovery", recoveryTestLease,
		[]uuid.UUID{f.blockchainID}, true, "")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := f.keys.Signer(t.Context(), outbound.DepositKey{
		WalletID: source.walletID, DerivationPath: source.path, Address: source.lower(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.PrepareSignedAttempt(t.Context(), execution.Lease, signer, SignedAttemptEstimate{
		GasLimit: 21_000, LegacyGasPrice: big.NewInt(1_000_000_000), ProviderID: preparationProviderID,
	}); err != nil {
		t.Fatalf("prepare the sweep: %v", err)
	}
	waitForRecoveryLeaseExpiry(t, f.db, sweepID)
	if err := f.store.recoverExpiredPreparedAttemptAllNetworks(t.Context(), "evm-sweep-recovery"); err != nil {
		t.Fatalf("recover the expired sweep: %v", err)
	}
	var recovered string
	if err := f.db.Raw(`
		SELECT (SELECT count(*) FROM outbound_reconciliation_cases WHERE withdrawal_id = ?) || '/' ||
		       (SELECT status FROM evm_nonce_allocations WHERE withdrawal_id = ?) || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = ? AND status = 'active')`,
		sweepID, sweepID, sweepID).Scan(&recovered).Error; err != nil || recovered != "1/reconciliation_required/1" {
		t.Fatalf("the recovered sweep left %q (%v), want its case open over its one active hold", recovered, err)
	}
}

// A signer whose key is not the row's is refused before anything is written: a deposit key signs its own sweep alone,
// the treasury's every other kind.
func TestASweepSignedByAnotherKeyIsRefused(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source, other := f.source(t, 33), f.source(t, 34)
	f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	execution, err := f.store.claim(t.Context(), "evm-sweep-key", time.Minute, []uuid.UUID{f.blockchainID}, true, "")
	if err != nil {
		t.Fatal(err)
	}
	estimate := SignedAttemptEstimate{
		GasLimit: 21_000, LegacyGasPrice: big.NewInt(1_000_000_000), ProviderID: preparationProviderID,
	}
	wrong, err := f.keys.Signer(t.Context(), outbound.DepositKey{
		WalletID: other.walletID, DerivationPath: other.path, Address: other.lower(),
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, signer := range map[string]withdrawal.TransactionSigner{
		"another deposit's key": wrong, "the treasury's key": testWallet(t, strings.Repeat("1", 64)),
	} {
		if _, err := f.store.PrepareSignedAttempt(t.Context(), execution.Lease, signer, estimate); !errors.Is(err,
			ErrSigningFailed) {
			t.Fatalf("%s signed the sweep: %v", name, err)
		}
	}
	if state := sweepState(t, f.db, execution.Lease.WithdrawalID); state != "signing/1/-/0/0/-" {
		t.Fatalf("a refused signer left %s, want nothing written", state)
	}
}
