package evmsweep

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
)

type fakeSweepWorkerStore struct {
	claimLease *PreparationLease
	claimErr   error
	authority  PendingNonceObservationAuthority

	currentCheckpointVersion int64
	prepared                 *PreparedSweepAttempt
	prepareErr               error
	preparedObservation      PendingNonceObservation
	prepareCalls             int
	releases                 int

	broadcastPreCallbackErr error
	broadcastCallbackErr    error
	broadcastCallbackHash   string
	broadcastCallbackCalled bool

	recoverCalls    int
	recoverOwner    string
	recoverNetworks []uuid.UUID
	recoverErr      error

	settleCalls    int
	settleOwner    string
	settleNetworks []uuid.UUID
	settleResult   SweepSettlementResult
	settleErr      error

	reconciliationLease *SweepReconciliationLease
	reconciliationErr   error
	retryCode           string
	retryCalls          int
	retryErr            error

	appliedObservation SweepReconciliationObservation
	applyOutcome       SweepReconciliationOutcome
	lastApplyOutcome   SweepReconciliationOutcome
	applyAuthorization *SweepRebroadcastAuthorization
	expectedWire       []byte
	applyErr           error

	rebroadcastWire          []byte
	rebroadcastPendingNonce  uint64
	rebroadcastPendingCalled int
	rebroadcastRawCalled     int
	rebroadcastRawErr        error

	adoptCalls int
	adoptErr   error

	// What the gateway's own transactions at or below the reference block had taken from the treasury.
	ownNonces uint64
}

func (store *fakeSweepWorkerStore) checkOwnNonces(_ context.Context, _ uuid.UUID, _ string, _ int64, answer uint64) error {
	if answer < store.ownNonces {
		return &evmoutbound.BelowOwnNoncesError{Answer: answer, Own: store.ownNonces}
	}
	return nil
}

func (store *fakeSweepWorkerStore) AdoptLandedSweep(
	context.Context, string, time.Duration, []uuid.UUID,
) (uuid.UUID, error) {
	store.adoptCalls++
	if store.adoptErr != nil {
		return uuid.Nil, store.adoptErr
	}
	return uuid.Nil, ErrNoLandedSweep
}

func (store *fakeSweepWorkerStore) broadcastLegsNotLanded(
	context.Context, []uuid.UUID, time.Duration,
) ([]broadcastLegCheck, error) {
	return nil, nil
}

func (store *fakeSweepWorkerStore) escalatedLegsNotLanded(context.Context, []uuid.UUID) ([]broadcastLegCheck, error) {
	return nil, nil
}

func (store *fakeSweepWorkerStore) consumedLegCandidates(context.Context, []uuid.UUID) ([]consumedLegCheck, error) {
	return nil, nil
}

func (store *fakeSweepWorkerStore) releaseConsumedLeg(context.Context, consumedLegCheck, uint64, string, string) error {
	return nil
}

func (store *fakeSweepWorkerStore) flagLeg(context.Context, broadcastLegCheck, string, string) error {
	return nil
}

func (store *fakeSweepWorkerStore) closeLandedLegFlags(context.Context, string, []uuid.UUID) error {
	return nil
}

func (store *fakeSweepWorkerStore) ClaimPreparation(
	context.Context,
	string,
	time.Duration,
	[]uuid.UUID,
) (*PreparationLease, error) {
	if store.claimErr != nil {
		return nil, store.claimErr
	}
	if store.claimLease == nil {
		return nil, ErrNoPreparation
	}
	lease := *store.claimLease
	return &lease, nil
}

func (store *fakeSweepWorkerStore) ObservationAuthorityForLease(
	context.Context,
	PreparationLease,
) (PendingNonceObservationAuthority, error) {
	return store.authority, nil
}

func (store *fakeSweepWorkerStore) PrepareSignedAttempt(
	_ context.Context,
	_ PreparationLease,
	observation PendingNonceObservation,
) (*PreparedSweepAttempt, error) {
	store.prepareCalls++
	store.preparedObservation = observation
	if store.prepareErr != nil {
		return nil, store.prepareErr
	}
	if store.currentCheckpointVersion != 0 &&
		observation.CheckpointVersion != store.currentCheckpointVersion {
		return nil, ErrExecutionConflict
	}
	if store.prepared == nil {
		return nil, ErrExecutionConflict
	}
	prepared := *store.prepared
	prepared.signedTransactionBytes = bytes.Clone(store.prepared.signedTransactionBytes)
	return &prepared, nil
}

func (store *fakeSweepWorkerStore) ReleaseUnsignedPlan(context.Context, PreparationLease) error {
	store.releases++
	return nil
}

func (store *fakeSweepWorkerStore) BroadcastInitial(
	ctx context.Context,
	prepared PreparedSweepAttempt,
	_ time.Duration,
	callbackTimeout time.Duration,
	callback InitialBroadcastCallback,
) error {
	if store.broadcastPreCallbackErr != nil {
		return store.broadcastPreCallbackErr
	}
	callbackContext, cancel := context.WithTimeout(ctx, callbackTimeout)
	defer cancel()
	store.broadcastCallbackCalled = true
	hash, err := callback(
		callbackContext,
		prepared.SignedTransactionBytes(),
	)
	store.broadcastCallbackErr = err
	store.broadcastCallbackHash = hash
	switch {
	case err != nil:
		return ErrInitialBroadcastAmbiguous
	case hash != prepared.TxHash:
		return ErrInitialBroadcastAmbiguous
	default:
		return nil
	}
}

func (store *fakeSweepWorkerStore) RecoverExpiredInitialBroadcastForNetworks(
	_ context.Context,
	owner string,
	networkIDs []uuid.UUID,
) error {
	store.recoverCalls++
	store.recoverOwner = owner
	store.recoverNetworks = append([]uuid.UUID(nil), networkIDs...)
	return store.recoverErr
}

func (store *fakeSweepWorkerStore) SettleNextCanonicalSweep(
	_ context.Context,
	owner string,
	networkIDs []uuid.UUID,
) (SweepSettlementResult, error) {
	store.settleCalls++
	store.settleOwner = owner
	store.settleNetworks = append([]uuid.UUID(nil), networkIDs...)
	return store.settleResult, store.settleErr
}

func (store *fakeSweepWorkerStore) ClaimSweepReconciliation(
	context.Context,
	string,
	time.Duration,
	[]uuid.UUID,
) (*SweepReconciliationLease, error) {
	if store.reconciliationErr != nil {
		return nil, store.reconciliationErr
	}
	if store.reconciliationLease == nil {
		return nil, ErrNoSweepReconciliation
	}
	lease := *store.reconciliationLease
	return &lease, nil
}

func (store *fakeSweepWorkerStore) RetrySweepReconciliation(
	_ context.Context,
	lease SweepReconciliationLease,
	_ time.Duration,
	safeErrorCode string,
) (SweepReconciliationOutcome, error) {
	store.retryCalls++
	store.retryCode = safeErrorCode
	return SweepReconciliationOutcome{
		Kind:   SweepReconciliationRetryNoSend,
		CaseID: lease.CaseID,
		Code:   safeErrorCode,
	}, store.retryErr
}

func (store *fakeSweepWorkerStore) ApplySweepReconciliationObservation(
	_ context.Context,
	lease SweepReconciliationLease,
	observation SweepReconciliationObservation,
	_ time.Duration,
) (SweepReconciliationOutcome, *SweepRebroadcastAuthorization, error) {
	store.appliedObservation = observation
	store.appliedObservation.transactionBytes = observation.TransactionBytes()
	if store.applyErr != nil {
		return SweepReconciliationOutcome{}, nil, store.applyErr
	}
	if observation.Kind == SweepReconciliationFound &&
		(!bytes.Equal(observation.TransactionBytes(), store.expectedWire) ||
			observation.TxHash != lease.TxHash) {
		store.lastApplyOutcome = SweepReconciliationOutcome{
			Kind:   SweepReconciliationAttentionNoSend,
			CaseID: lease.CaseID,
			Code:   sweepReconciliationBytesMismatchCode,
		}
		return store.lastApplyOutcome, nil, nil
	}
	if observation.Kind == SweepReconciliationNotFound &&
		observation.PendingNonce != lease.Nonce {
		code := sweepReconciliationNonceAheadCode
		if observation.PendingNonce < lease.Nonce {
			code = sweepReconciliationNonceBehindCode
		}
		store.lastApplyOutcome = SweepReconciliationOutcome{
			Kind:   SweepReconciliationRetryNoSend,
			CaseID: lease.CaseID,
			Code:   code,
		}
		return store.lastApplyOutcome, nil, nil
	}
	store.lastApplyOutcome = store.applyOutcome
	return store.applyOutcome, store.applyAuthorization, nil
}

func (store *fakeSweepWorkerStore) RebroadcastSweepReconciliation(
	ctx context.Context,
	authorization SweepRebroadcastAuthorization,
	_ time.Duration,
	callbackTimeout time.Duration,
	_ time.Duration,
	pendingNonce SweepPendingNonceCallback,
	rawSend SweepRawSendCallback,
) (SweepReconciliationOutcome, error) {
	callbackContext, cancel := context.WithTimeout(ctx, callbackTimeout)
	defer cancel()
	store.rebroadcastPendingCalled++
	nonce, err := pendingNonce(
		callbackContext,
		authorization.BlockchainID,
		authorization.SourceAddress,
	)
	store.rebroadcastPendingNonce = nonce
	if err != nil || nonce != authorization.Nonce {
		return SweepReconciliationOutcome{
			Kind:   SweepReconciliationRetryNoSend,
			CaseID: authorization.CaseID,
		}, nil
	}
	store.rebroadcastRawCalled++
	hash, err := rawSend(callbackContext, SweepRebroadcastRequest{
		BlockchainID:           authorization.BlockchainID,
		SourceAddress:          authorization.SourceAddress,
		Nonce:                  authorization.Nonce,
		TxHash:                 authorization.TxHash,
		signedTransactionBytes: bytes.Clone(store.rebroadcastWire),
	})
	store.rebroadcastRawErr = err
	if err != nil || hash != authorization.TxHash {
		return SweepReconciliationOutcome{
			Kind:   SweepReconciliationRebroadcastAmbiguous,
			CaseID: authorization.CaseID,
		}, nil
	}
	return SweepReconciliationOutcome{
		Kind:   SweepReconciliationRebroadcastAccepted,
		CaseID: authorization.CaseID,
		TxHash: hash,
	}, nil
}

type fakeSweepWorkerNode struct {
	mu sync.Mutex

	chainID        *big.Int
	chainErr       error
	waitForContext bool
	head           *types.Header
	headErr        error
	reference      *types.Header
	referenceErr   error
	nonces         []uint64
	nonceErrors    []error
	nonceErr       error
	found          *types.Transaction
	lookupErr      error
	sendHash       common.Hash
	sendErr        error
	sendHook       func()
	mutateSend     bool
	// The account nonce eth_getTransactionCount answers at a block; unset, it refuses, and it can hang instead.
	canonicalNonce *uint64
	canonicalHangs bool

	chainCalls     int
	headCalls      int
	referenceCalls int
	nonceCalls     int
	lookupCalls    int
	sends          [][]byte
	callOrder      []string
	canonicalReads []gethrpc.BlockNumberOrHash
}

func (node *fakeSweepWorkerNode) ChainID(ctx context.Context) (*big.Int, error) {
	node.mu.Lock()
	node.chainCalls++
	node.callOrder = append(node.callOrder, "chain_id")
	wait := node.waitForContext
	err := node.chainErr
	var chainID *big.Int
	if node.chainID != nil {
		chainID = new(big.Int).Set(node.chainID)
	}
	node.mu.Unlock()
	if wait {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return chainID, err
}

func (node *fakeSweepWorkerNode) HeaderByNumber(
	_ context.Context,
	number *big.Int,
) (*types.Header, error) {
	node.mu.Lock()
	defer node.mu.Unlock()
	if number == nil {
		node.headCalls++
		node.callOrder = append(node.callOrder, "head")
		if node.headErr != nil {
			return nil, node.headErr
		}
		if node.head == nil {
			return nil, nil
		}
		return types.CopyHeader(node.head), nil
	}
	node.referenceCalls++
	node.callOrder = append(node.callOrder, "reference")
	if node.referenceErr != nil {
		return nil, node.referenceErr
	}
	return types.CopyHeader(node.reference), nil
}

func (node *fakeSweepWorkerNode) PendingNonceAt(
	context.Context,
	common.Address,
) (uint64, error) {
	node.mu.Lock()
	defer node.mu.Unlock()
	node.nonceCalls++
	node.callOrder = append(node.callOrder, "pending_nonce")
	if len(node.nonceErrors) > 0 {
		err := node.nonceErrors[0]
		if len(node.nonceErrors) > 1 {
			node.nonceErrors = node.nonceErrors[1:]
		}
		if err != nil {
			return 0, err
		}
	}
	if node.nonceErr != nil {
		return 0, node.nonceErr
	}
	if len(node.nonces) == 0 {
		return 0, nil
	}
	nonce := node.nonces[0]
	if len(node.nonces) > 1 {
		node.nonces = node.nonces[1:]
	}
	return nonce, nil
}

func (node *fakeSweepWorkerNode) TransactionByHash(
	context.Context,
	common.Hash,
) (*types.Transaction, bool, error) {
	node.mu.Lock()
	defer node.mu.Unlock()
	node.lookupCalls++
	node.callOrder = append(node.callOrder, "lookup")
	return node.found, false, node.lookupErr
}

func (node *fakeSweepWorkerNode) SendRawTransaction(
	_ context.Context,
	wire []byte,
) (common.Hash, error) {
	node.mu.Lock()
	node.sends = append(node.sends, bytes.Clone(wire))
	node.callOrder = append(node.callOrder, "send")
	hook := node.sendHook
	mutate := node.mutateSend
	hash := node.sendHash
	err := node.sendErr
	if mutate && len(wire) > 0 {
		wire[0] ^= 0xff
	}
	node.mu.Unlock()
	if hook != nil {
		hook()
	}
	return hash, err
}

func (*fakeSweepWorkerNode) String() string {
	return "https://operator:mnemonic-secret@rpc.invalid"
}

// Only the account nonce at a block, and only where a test sets an answer.
func (node *fakeSweepWorkerNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	node.mu.Lock()
	if len(args) == 2 && method == "eth_getTransactionCount" {
		if selector, ok := args[1].(gethrpc.BlockNumberOrHash); ok {
			node.canonicalReads = append(node.canonicalReads, selector)
		}
	}
	answer, hangs := node.canonicalNonce, node.canonicalHangs
	node.mu.Unlock()
	if hangs {
		<-ctx.Done()
		return ctx.Err()
	}
	if answer == nil || method != "eth_getTransactionCount" {
		return errors.New("fake sweep worker node has no raw RPC")
	}
	nonce := hexutil.Uint64(*answer)
	*(result.(**hexutil.Uint64)) = &nonce
	return nil
}

func (node *fakeSweepWorkerNode) order() []string {
	node.mu.Lock()
	defer node.mu.Unlock()
	return append([]string(nil), node.callOrder...)
}

type sweepWorkerFixture struct {
	store       *fakeSweepWorkerStore
	node        *fakeSweepWorkerNode
	worker      *SweepWorker
	network     SweepWorkerNetwork
	lease       PreparationLease
	authority   PendingNonceObservationAuthority
	prepared    PreparedSweepAttempt
	transaction *types.Transaction
	wire        []byte
}

func newSweepWorkerFixture(t *testing.T) sweepWorkerFixture {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	blockchainID := uuid.New()
	source := strings.ToLower(common.HexToAddress(
		"0x1000000000000000000000000000000000000001",
	).Hex())
	destination := common.HexToAddress(
		"0x2000000000000000000000000000000000000002",
	)
	transaction := types.NewTx(&types.LegacyTx{
		Nonce:    7,
		GasPrice: big.NewInt(1),
		Gas:      21_000,
		To:       &destination,
		Value:    big.NewInt(1),
	})
	wire, err := transaction.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	reference := &types.Header{
		ParentHash: common.HexToHash("0x01"),
		Number:     big.NewInt(42),
		Time:       1,
		GasLimit:   30_000_000,
		Extra:      []byte("reference"),
	}
	lease := PreparationLease{
		ExecutionID:    uuid.New(),
		SessionID:      uuid.New(),
		ItemID:         uuid.New(),
		BlockchainID:   blockchainID,
		ChainAssetID:   uuid.New(),
		PlanID:         uuid.New(),
		PlanGeneration: 1,
		LegOrdinal:     0,
		Kind:           "native_transfer",
		SourceAddress:  source,
		Namespace:      EIP155Profile.Namespace,
		Owner:          "sweep-worker-test",
		FencingToken:   1,
		AttemptCount:   1,
		MaxAttempts:    20,
		AcquiredAt:     now.Add(-time.Second),
		ExpiresAt:      now.Add(time.Minute),
	}
	authority := PendingNonceObservationAuthority{
		BlockchainID:           blockchainID,
		EIP155ChainID:          1,
		SourceAddress:          source,
		CheckpointID:           uuid.New(),
		CheckpointVersion:      3,
		ReferenceBlockID:       uuid.New(),
		ReferenceBlockPosition: 42,
		ReferenceBlockHash:     strings.ToLower(reference.Hash().Hex()),
		ObservedAt:             now,
	}
	prepared := PreparedSweepAttempt{
		ExecutionID:            lease.ExecutionID,
		ExecutionFencingToken:  lease.FencingToken,
		NonceStateID:           uuid.New(),
		NonceAllocationID:      uuid.New(),
		AllocationFencingToken: 1,
		Nonce:                  transaction.Nonce(),
		SignedIntentID:         uuid.New(),
		BroadcastAttemptID:     uuid.New(),
		BroadcastAttemptToken:  uuid.New(),
		AttemptNumber:          1,
		ProviderID:             "worker-test",
		TxHash:                 strings.ToLower(transaction.Hash().Hex()),
		SignedAt:               now,
		BroadcastStartedAt:     now,
		signedTransactionBytes: bytes.Clone(wire),
	}
	node := &fakeSweepWorkerNode{
		chainID:   big.NewInt(1),
		head:      &types.Header{Number: big.NewInt(50), Time: 2},
		reference: reference,
		nonces:    []uint64{transaction.Nonce()},
		lookupErr: ethereum.NotFound,
		sendHash:  transaction.Hash(),
	}
	network, err := NewSweepWorkerNetwork(
		blockchainID,
		1,
		"worker-test",
		node,
		testSweepPlanningViews(t, blockchainID, 1, "worker-test"),
	)
	if err != nil {
		t.Fatal(err)
	}
	store := &fakeSweepWorkerStore{
		claimLease:               &lease,
		authority:                authority,
		currentCheckpointVersion: authority.CheckpointVersion,
		prepared:                 &prepared,
	}
	worker, err := NewSweepWorker(
		store,
		sharedUnitPlanningStore(t),
		SweepWorkerConfig{
			Owner:              lease.Owner,
			LeaseDuration:      time.Minute,
			ObservationTimeout: time.Second,
			BroadcastTimeout:   time.Second,
			RetryDelay:         time.Second,
			PlanningPageSize:   250,
		},
		[]SweepWorkerNetwork{network},
	)
	if err != nil {
		t.Fatal(err)
	}
	worker.reobserve = func(context.Context, SweepWorkerNetwork, PreparationLease) error { return nil }
	return sweepWorkerFixture{
		store: store, node: node, worker: worker, network: network,
		lease: lease, authority: authority, prepared: prepared,
		transaction: transaction, wire: wire,
	}
}

func (fixture sweepWorkerFixture) enableReconciliation(
	pendingNonces ...uint64,
) {
	fixture.store.claimLease = nil
	fixture.store.claimErr = ErrNoPreparation
	lease := SweepReconciliationLease{
		CaseID:                        uuid.New(),
		SessionID:                     fixture.lease.SessionID,
		ItemID:                        fixture.lease.ItemID,
		ExecutionID:                   fixture.lease.ExecutionID,
		BlockchainID:                  fixture.lease.BlockchainID,
		ChainAssetID:                  fixture.lease.ChainAssetID,
		NonceStateID:                  fixture.prepared.NonceStateID,
		NonceAllocationID:             fixture.prepared.NonceAllocationID,
		SignedTransactionIntentID:     fixture.prepared.SignedIntentID,
		OriginalBroadcastAttemptID:    fixture.prepared.BroadcastAttemptID,
		OriginalBroadcastAttemptToken: fixture.prepared.BroadcastAttemptToken,
		SourceAddress:                 fixture.lease.SourceAddress,
		Nonce:                         fixture.prepared.Nonce,
		TxHash:                        fixture.prepared.TxHash,
		ProviderID:                    fixture.network.providerID,
		Owner:                         fixture.lease.Owner,
		FencingToken:                  1,
		AttemptCount:                  1,
		MaxAttempts:                   20,
		AcquiredAt:                    fixture.authority.ObservedAt,
		ExpiresAt:                     fixture.authority.ObservedAt.Add(time.Minute),
	}
	authorization := SweepRebroadcastAuthorization{
		CaseID:                    lease.CaseID,
		SessionID:                 lease.SessionID,
		ItemID:                    lease.ItemID,
		ExecutionID:               lease.ExecutionID,
		BlockchainID:              lease.BlockchainID,
		ChainAssetID:              lease.ChainAssetID,
		NonceStateID:              lease.NonceStateID,
		NonceAllocationID:         lease.NonceAllocationID,
		SignedTransactionIntentID: lease.SignedTransactionIntentID,
		BroadcastAttemptID:        uuid.New(),
		BroadcastAttemptToken:     uuid.New(),
		SourceAddress:             lease.SourceAddress,
		Nonce:                     lease.Nonce,
		TxHash:                    lease.TxHash,
		ProviderID:                lease.ProviderID,
		Owner:                     lease.Owner,
		ReconciliationFence:       lease.FencingToken,
		AttemptNumber:             2,
	}
	fixture.store.reconciliationLease = &lease
	fixture.store.applyOutcome = SweepReconciliationOutcome{
		Kind:               SweepReconciliationRebroadcastStarted,
		CaseID:             lease.CaseID,
		BroadcastAttemptID: authorization.BroadcastAttemptID,
		AttemptNumber:      authorization.AttemptNumber,
		TxHash:             lease.TxHash,
	}
	fixture.store.applyAuthorization = &authorization
	fixture.store.rebroadcastWire = bytes.Clone(fixture.wire)
	fixture.store.expectedWire = bytes.Clone(fixture.wire)
	fixture.node.mu.Lock()
	fixture.node.nonces = append([]uint64(nil), pendingNonces...)
	fixture.node.mu.Unlock()
}

func TestSweepWorkerProcessNextBroadcastsExactPreparedBytes(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	fixture.node.mutateSend = true

	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("ProcessNext() error = %v", err)
	}
	if fixture.store.prepareCalls != 1 ||
		fixture.store.preparedObservation.PendingNonce != fixture.prepared.Nonce ||
		fixture.store.preparedObservation.CheckpointID != fixture.authority.CheckpointID ||
		fixture.store.preparedObservation.ReferenceBlockHash != fixture.authority.ReferenceBlockHash {
		t.Fatalf("prepared observation = %+v", fixture.store.preparedObservation)
	}
	if !fixture.store.broadcastCallbackCalled ||
		fixture.store.broadcastCallbackHash != fixture.prepared.TxHash {
		t.Fatalf(
			"broadcast callback = called:%t hash:%s err:%v",
			fixture.store.broadcastCallbackCalled,
			fixture.store.broadcastCallbackHash,
			fixture.store.broadcastCallbackErr,
		)
	}
	if len(fixture.node.sends) != 1 ||
		!bytes.Equal(fixture.node.sends[0], fixture.wire) {
		t.Fatalf("node sends = %x", fixture.node.sends)
	}
	if !bytes.Equal(fixture.store.prepared.SignedTransactionBytes(), fixture.wire) {
		t.Fatal("node mutation changed immutable prepared bytes")
	}
	if got := strings.Join(fixture.node.order(), ","); got !=
		"chain_id,head,reference,pending_nonce,send" {
		t.Fatalf("initial provider call order = %s", got)
	}
}

func TestSweepWorkerPreCallbackAuthorizationRejectionNeverSends(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	fixture.store.broadcastPreCallbackErr = ErrInitialBroadcastRejected

	err := fixture.worker.ProcessNext(t.Context())
	if !errors.Is(err, ErrInitialBroadcastRejected) {
		t.Fatalf("ProcessNext() error = %v", err)
	}
	if fixture.store.broadcastCallbackCalled || len(fixture.node.sends) != 0 {
		t.Fatal("pre-callback rejection entered the node callback")
	}
}

func TestSweepWorkerCallbackErrorIsAmbiguousAndRedacted(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	const secret = "https://user:mnemonic-secret@rpc.invalid"
	fixture.node.sendErr = errors.New(secret)

	err := fixture.worker.ProcessNext(t.Context())
	if !errors.Is(err, ErrInitialBroadcastAmbiguous) {
		t.Fatalf("ProcessNext() error = %v", err)
	}
	if !fixture.store.broadcastCallbackCalled ||
		len(fixture.node.sends) != 1 ||
		fixture.store.broadcastCallbackErr == nil {
		t.Fatal("callback error was not classified after callback entry")
	}
	for _, rendered := range []string{
		fmt.Sprintf("%v", fixture.store.broadcastCallbackErr),
		fmt.Sprintf("%#v", fixture.store.broadcastCallbackErr),
	} {
		if strings.Contains(rendered, secret) ||
			rendered != ErrSweepWorkerNode.Error() {
			t.Fatalf("callback error leaked provider detail: %q", rendered)
		}
	}
}

func TestSweepWorkerStaleObservationAuthorityNeverSignsOrSends(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	fixture.store.currentCheckpointVersion++

	err := fixture.worker.ProcessNext(t.Context())
	if !errors.Is(err, ErrExecutionConflict) {
		t.Fatalf("ProcessNext() error = %v", err)
	}
	if fixture.store.prepareCalls != 1 ||
		fixture.store.broadcastCallbackCalled ||
		len(fixture.node.sends) != 0 {
		t.Fatal("stale advisory authority reached broadcast")
	}
}

// A token leg behind its top-up waiting the fee out fails no cycle: it is named, its plan kept, and nothing is sent.
func TestSweepWorkerATokenLegWaitingOutTheFeeFailsNoCycle(t *testing.T) {
	fixture := newSweepWorkerFixture(t)
	fixture.asLeg("token_transfer")
	fixture.store.prepareErr = ErrTokenLegAboveItsCeiling
	logs := captureWorkerLog(t)
	if err := fixture.worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("ProcessNext() error = %v, want the wait named and the cycle clean", err)
	}
	if fixture.store.prepareCalls != 1 || fixture.store.releases != 0 || fixture.store.broadcastCallbackCalled ||
		len(fixture.node.sends) != 0 {
		t.Fatal("a token leg waiting out the fee ended its plan or reached broadcast")
	}
	if !strings.Contains(logs.String(), "token leg waits unsigned") {
		t.Fatalf("the wait was not named: %s", logs.String())
	}
}

func TestSweepWorkerInitialNodeDriftAndErrorsNeverPrepareOrSend(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(*fakeSweepWorkerNode)
	}{
		{
			name: "chain ID drift",
			mutate: func(node *fakeSweepWorkerNode) {
				node.chainID = big.NewInt(2)
			},
		},
		{
			name: "chain ID read error",
			mutate: func(node *fakeSweepWorkerNode) {
				node.chainErr = errors.New("secret chain error")
			},
		},
		{
			name: "head behind reference",
			mutate: func(node *fakeSweepWorkerNode) {
				node.head = &types.Header{Number: big.NewInt(41)}
			},
		},
		{
			name: "head read error",
			mutate: func(node *fakeSweepWorkerNode) {
				node.headErr = errors.New("secret head error")
			},
		},
		{
			name: "reference position drift",
			mutate: func(node *fakeSweepWorkerNode) {
				node.reference = types.CopyHeader(node.reference)
				node.reference.Number = big.NewInt(43)
			},
		},
		{
			name: "reference hash drift",
			mutate: func(node *fakeSweepWorkerNode) {
				node.reference = types.CopyHeader(node.reference)
				node.reference.Extra = []byte("different reference")
			},
		},
		{
			name: "reference read error",
			mutate: func(node *fakeSweepWorkerNode) {
				node.referenceErr = errors.New("secret reference error")
			},
		},
		{
			name: "pending nonce error",
			mutate: func(node *fakeSweepWorkerNode) {
				node.nonceErr = errors.New("secret nonce error")
			},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newSweepWorkerFixture(t)
			testCase.mutate(fixture.node)

			err := fixture.worker.ProcessNext(t.Context())
			if err == nil {
				t.Fatal("ProcessNext() unexpectedly succeeded")
			}
			if fixture.store.prepareCalls != 0 ||
				fixture.store.broadcastCallbackCalled ||
				len(fixture.node.sends) != 0 {
				t.Fatal("invalid initial node evidence reached preparation or send")
			}
			if strings.Contains(fmt.Sprintf("%v", err), "secret") {
				t.Fatalf("initial node error leaked detail: %v", err)
			}
		})
	}
}

func TestSweepWorkerInitialProviderHashMismatchIsAmbiguous(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	fixture.node.sendHash = common.HexToHash(
		"0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
	)

	err := fixture.worker.ProcessNext(t.Context())
	if !errors.Is(err, ErrInitialBroadcastAmbiguous) ||
		!errors.Is(fixture.store.broadcastCallbackErr, ErrSweepWorkerHashDrift) ||
		len(fixture.node.sends) != 1 {
		t.Fatalf(
			"hash mismatch = process:%v callback:%v sends:%d",
			err,
			fixture.store.broadcastCallbackErr,
			len(fixture.node.sends),
		)
	}
}

func TestSweepWorkerClaimedUnwiredNetworkNeverTouchesNode(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	foreign := fixture.lease
	foreign.BlockchainID = uuid.New()
	fixture.store.claimLease = &foreign

	err := fixture.worker.ProcessNext(t.Context())
	if !errors.Is(err, ErrSweepWorkerUnwired) {
		t.Fatalf("ProcessNext() error = %v", err)
	}
	if fixture.node.chainCalls != 0 ||
		fixture.node.nonceCalls != 0 ||
		len(fixture.node.sends) != 0 {
		t.Fatal("unwired claim touched the configured node")
	}
}

func TestSweepWorkerReconciliationResolvesExactObservedWithoutSend(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	fixture.enableReconciliation(fixture.prepared.Nonce)
	fixture.node.lookupErr = nil
	fixture.node.found = fixture.transaction
	fixture.store.applyOutcome = SweepReconciliationOutcome{
		Kind:   SweepReconciliationResolvedNoSend,
		CaseID: fixture.store.reconciliationLease.CaseID,
		TxHash: fixture.prepared.TxHash,
	}
	fixture.store.applyAuthorization = nil

	if err := fixture.worker.ReconcileNext(t.Context()); err != nil {
		t.Fatalf("ReconcileNext() error = %v", err)
	}
	if fixture.store.appliedObservation.Kind != SweepReconciliationFound ||
		fixture.store.appliedObservation.TxHash != fixture.prepared.TxHash ||
		!bytes.Equal(
			fixture.store.appliedObservation.TransactionBytes(),
			fixture.wire,
		) {
		t.Fatalf("applied observation = %v", fixture.store.appliedObservation)
	}
	if len(fixture.node.sends) != 0 ||
		fixture.store.rebroadcastPendingCalled != 0 ||
		fixture.store.rebroadcastRawCalled != 0 {
		t.Fatal("exact observed transaction was rebroadcast")
	}
}

func TestSweepWorkerReconciliationRebroadcastsOnlyOnExactNonce(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	fixture.enableReconciliation(
		fixture.prepared.Nonce,
		fixture.prepared.Nonce,
	)

	if err := fixture.worker.ReconcileNext(t.Context()); err != nil {
		t.Fatalf("ReconcileNext() error = %v", err)
	}
	if fixture.store.appliedObservation.Kind != SweepReconciliationNotFound ||
		fixture.store.appliedObservation.PendingNonce != fixture.prepared.Nonce {
		t.Fatalf("not-found observation = %v", fixture.store.appliedObservation)
	}
	if fixture.store.rebroadcastPendingCalled != 1 ||
		fixture.store.rebroadcastRawCalled != 1 ||
		len(fixture.node.sends) != 1 ||
		!bytes.Equal(fixture.node.sends[0], fixture.wire) {
		t.Fatal("exact nonce did not rebroadcast exact immutable bytes once")
	}
	// The head is read so an underpriced rebroadcast is never authorized.
	if got := strings.Join(fixture.node.order(), ","); got !=
		"chain_id,lookup,pending_nonce,head,chain_id,pending_nonce,send" {
		t.Fatalf("reconciliation provider call order = %s", got)
	}
}

func TestSweepWorkerReconciliationPreliminaryNonceDriftNeverAuthorizesSend(
	t *testing.T,
) {
	tests := []struct {
		name  string
		nonce func(uint64) uint64
		code  string
	}{
		{
			name:  "ahead",
			nonce: func(value uint64) uint64 { return value + 1 },
			code:  sweepReconciliationNonceAheadCode,
		},
		{
			name:  "behind",
			nonce: func(value uint64) uint64 { return value - 1 },
			code:  sweepReconciliationNonceBehindCode,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newSweepWorkerFixture(t)
			fixture.enableReconciliation(
				testCase.nonce(fixture.prepared.Nonce),
			)
			// A drifted nonce is never resent, so the head is not asked.
			fixture.node.headErr = errors.New("secret head error")

			if err := fixture.worker.ReconcileNext(t.Context()); err != nil {
				t.Fatalf("ReconcileNext() error = %v", err)
			}
			if fixture.store.lastApplyOutcome.Code != testCase.code ||
				fixture.store.rebroadcastPendingCalled != 0 ||
				fixture.store.rebroadcastRawCalled != 0 ||
				len(fixture.node.sends) != 0 {
				t.Fatalf(
					"preliminary drift = outcome:%+v pending:%d raw:%d sends:%d",
					fixture.store.lastApplyOutcome,
					fixture.store.rebroadcastPendingCalled,
					fixture.store.rebroadcastRawCalled,
					len(fixture.node.sends),
				)
			}
		})
	}
}

func TestSweepWorkerReconciliationFinalNonceDriftAndErrorNeverSend(
	t *testing.T,
) {
	tests := []struct {
		name       string
		finalNonce func(uint64) uint64
		finalErr   error
	}{
		{
			name:       "ahead",
			finalNonce: func(value uint64) uint64 { return value + 1 },
		},
		{
			name:       "behind",
			finalNonce: func(value uint64) uint64 { return value - 1 },
		},
		{
			name:       "provider error",
			finalNonce: func(value uint64) uint64 { return value },
			finalErr:   errors.New("secret final nonce error"),
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newSweepWorkerFixture(t)
			fixture.enableReconciliation(
				fixture.prepared.Nonce,
				testCase.finalNonce(fixture.prepared.Nonce),
			)
			if testCase.finalErr != nil {
				fixture.node.nonceErrors = []error{nil, testCase.finalErr}
			}

			if err := fixture.worker.ReconcileNext(t.Context()); err != nil {
				t.Fatalf("ReconcileNext() error = %v", err)
			}
			if fixture.store.rebroadcastPendingCalled != 1 ||
				fixture.store.rebroadcastRawCalled != 0 ||
				len(fixture.node.sends) != 0 {
				t.Fatal("final pending nonce drift/error reached raw send")
			}
		})
	}
}

func TestSweepWorkerReconciliationRetriesLookupErrorsWithoutNonceOrSend(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	fixture.enableReconciliation(fixture.prepared.Nonce)
	fixture.node.lookupErr = errors.New("https://user:password@rpc.invalid")

	if err := fixture.worker.ReconcileNext(t.Context()); err != nil {
		t.Fatalf("ReconcileNext() error = %v", err)
	}
	if fixture.store.retryCalls != 1 ||
		fixture.store.retryCode != sweepReconciliationLookupFailedCode ||
		fixture.node.nonceCalls != 0 ||
		len(fixture.node.sends) != 0 {
		t.Fatal("lookup error was treated as explicit not-found")
	}
}

func TestSweepWorkerReconciliationReadFailuresRetryWithoutSend(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		mutate   func(*fakeSweepWorkerNode)
		wantCode string
	}{
		{
			name: "chain ID drift",
			mutate: func(node *fakeSweepWorkerNode) {
				node.chainID = big.NewInt(2)
			},
			wantCode: sweepReconciliationNodeIdentityCode,
		},
		{
			// Unanswered is back-pressure, refunded as a lookup; another chain is not.
			name: "chain ID read error",
			mutate: func(node *fakeSweepWorkerNode) {
				node.chainErr = errors.New("secret chain id error")
			},
			wantCode: sweepReconciliationLookupFailedCode,
		},
		{
			name: "nil transaction and nil error",
			mutate: func(node *fakeSweepWorkerNode) {
				node.lookupErr = nil
				node.found = nil
			},
			wantCode: sweepReconciliationLookupFailedCode,
		},
		{
			name: "not-found pending nonce error",
			mutate: func(node *fakeSweepWorkerNode) {
				node.lookupErr = ethereum.NotFound
				node.nonceErr = errors.New("secret pending nonce error")
			},
			wantCode: sweepReconciliationLookupFailedCode,
		},
		{
			name: "not-found head read error",
			mutate: func(node *fakeSweepWorkerNode) {
				node.lookupErr = ethereum.NotFound
				node.headErr = errors.New("secret head error")
			},
			wantCode: sweepReconciliationLookupFailedCode,
		},
		{
			name: "not-found head missing",
			mutate: func(node *fakeSweepWorkerNode) {
				node.lookupErr = ethereum.NotFound
				node.head = nil
			},
			wantCode: sweepReconciliationLookupFailedCode,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newSweepWorkerFixture(t)
			fixture.enableReconciliation(fixture.prepared.Nonce)
			testCase.mutate(fixture.node)

			if err := fixture.worker.ReconcileNext(t.Context()); err != nil {
				t.Fatalf("ReconcileNext() error = %v", err)
			}
			if fixture.store.retryCalls != 1 ||
				fixture.store.retryCode != testCase.wantCode ||
				fixture.store.rebroadcastPendingCalled != 0 ||
				fixture.store.rebroadcastRawCalled != 0 ||
				len(fixture.node.sends) != 0 {
				t.Fatalf(
					"read failure = retries:%d code:%s pending:%d raw:%d sends:%d",
					fixture.store.retryCalls,
					fixture.store.retryCode,
					fixture.store.rebroadcastPendingCalled,
					fixture.store.rebroadcastRawCalled,
					len(fixture.node.sends),
				)
			}
		})
	}
}

func TestSweepWorkerReconciliationObservedMismatchNeverSends(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	fixture.enableReconciliation(fixture.prepared.Nonce)
	destination := common.HexToAddress(
		"0x3000000000000000000000000000000000000003",
	)
	fixture.node.lookupErr = nil
	fixture.node.found = types.NewTx(&types.LegacyTx{
		Nonce:    fixture.prepared.Nonce,
		GasPrice: big.NewInt(1),
		Gas:      21_000,
		To:       &destination,
		Value:    big.NewInt(1),
	})

	if err := fixture.worker.ReconcileNext(t.Context()); err != nil {
		t.Fatalf("ReconcileNext() error = %v", err)
	}
	if fixture.store.lastApplyOutcome.Kind !=
		SweepReconciliationAttentionNoSend ||
		fixture.store.lastApplyOutcome.Code !=
			sweepReconciliationBytesMismatchCode ||
		fixture.store.rebroadcastPendingCalled != 0 ||
		fixture.store.rebroadcastRawCalled != 0 ||
		len(fixture.node.sends) != 0 {
		t.Fatal("observed transaction mismatch reached rebroadcast")
	}
}

func TestSweepWorkerReconciliationRawSendFailuresAreAmbiguous(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(*fakeSweepWorkerNode)
		match  func(error) bool
	}{
		{
			name: "provider error",
			mutate: func(node *fakeSweepWorkerNode) {
				node.sendErr = errors.New("secret raw send error")
			},
			match: func(err error) bool {
				var nodeErr *SweepWorkerNodeError
				return errors.As(err, &nodeErr)
			},
		},
		{
			name: "provider hash mismatch",
			mutate: func(node *fakeSweepWorkerNode) {
				node.sendHash = common.HexToHash(
					"0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
				)
			},
			match: func(err error) bool {
				return errors.Is(err, ErrSweepWorkerHashDrift)
			},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newSweepWorkerFixture(t)
			fixture.enableReconciliation(
				fixture.prepared.Nonce,
				fixture.prepared.Nonce,
			)
			testCase.mutate(fixture.node)

			if err := fixture.worker.ReconcileNext(t.Context()); err != nil {
				t.Fatalf("ReconcileNext() error = %v", err)
			}
			if fixture.store.rebroadcastRawCalled != 1 ||
				!testCase.match(fixture.store.rebroadcastRawErr) ||
				len(fixture.node.sends) != 1 {
				t.Fatalf(
					"raw send classification = calls:%d err:%v sends:%d",
					fixture.store.rebroadcastRawCalled,
					fixture.store.rebroadcastRawErr,
					len(fixture.node.sends),
				)
			}
			if strings.Contains(
				fmt.Sprintf("%v", fixture.store.rebroadcastRawErr),
				"secret",
			) {
				t.Fatal("raw send error leaked provider detail")
			}
		})
	}
}

func TestSweepWorkerCancellationAfterPrepareUsesBoundedUncancelledBroadcast(
	t *testing.T,
) {
	fixture := newSweepWorkerFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	fixture.node.sendHook = cancel

	if err := fixture.worker.ProcessNext(ctx); err != nil {
		t.Fatalf("ProcessNext() error = %v", err)
	}
	if !errors.Is(ctx.Err(), context.Canceled) ||
		!fixture.store.broadcastCallbackCalled ||
		len(fixture.node.sends) != 1 {
		t.Fatal("caller cancellation skipped durable post-prepare broadcast classification")
	}
}

func TestSweepWorkerRecoverExpiredPerformsNoNodeCall(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)

	if err := fixture.worker.RecoverExpired(t.Context()); err != nil {
		t.Fatalf("RecoverExpired() error = %v", err)
	}
	if fixture.store.recoverCalls != 1 ||
		fixture.store.recoverOwner != fixture.lease.Owner ||
		len(fixture.store.recoverNetworks) != 1 ||
		fixture.store.recoverNetworks[0] != fixture.lease.BlockchainID {
		t.Fatalf(
			"recovery = calls:%d owner:%s networks:%v",
			fixture.store.recoverCalls,
			fixture.store.recoverOwner,
			fixture.store.recoverNetworks,
		)
	}
	if fixture.node.chainCalls != 0 ||
		fixture.node.lookupCalls != 0 ||
		len(fixture.node.sends) != 0 {
		t.Fatal("crash recovery touched a node")
	}
}

func TestSweepWorkerObservationTimeoutNeverPreparesOrSends(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	fixture.node.waitForContext = true
	fixture.worker.observationTimeout = 10 * time.Millisecond

	err := fixture.worker.ProcessNext(t.Context())
	var nodeErr *SweepWorkerNodeError
	if !errors.As(err, &nodeErr) ||
		!errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ProcessNext() error = %v", err)
	}
	if fixture.store.prepareCalls != 0 ||
		fixture.store.broadcastCallbackCalled ||
		len(fixture.node.sends) != 0 {
		t.Fatal("timed-out observation reached preparation or send")
	}
}

func TestSweepWorkerRedactsNodeAndErrorSecrets(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	const secret = "https://operator:mnemonic-secret@rpc.invalid"
	nodeError := &SweepWorkerNodeError{cause: errors.New(secret)}
	workerJSON, err := json.Marshal(fixture.worker)
	if err != nil {
		t.Fatal(err)
	}
	errorJSON, err := json.Marshal(nodeError)
	if err != nil {
		t.Fatal(err)
	}
	networkJSON, err := json.Marshal(fixture.network)
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{
		fmt.Sprintf("%v", fixture.worker),
		fmt.Sprintf("%#v", fixture.worker),
		string(workerJSON),
		fmt.Sprintf("%v", fixture.network),
		fmt.Sprintf("%+v", fixture.network),
		fmt.Sprintf("%#v", fixture.network),
		fmt.Sprintf("%v", &fixture.network),
		fmt.Sprintf("%+v", &fixture.network),
		fmt.Sprintf("%#v", &fixture.network),
		string(networkJSON),
		fmt.Sprintf("%v", nodeError),
		fmt.Sprintf("%#v", nodeError),
		string(errorJSON),
	} {
		if strings.Contains(rendered, secret) ||
			strings.Contains(rendered, "mnemonic-secret") {
			t.Fatalf("secret leaked from worker boundary: %q", rendered)
		}
	}
}

func TestNewSweepWorkerRejectsUnsafeCallbackBudgetAndTypedNilNode(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	config := SweepWorkerConfig{
		Owner:              fixture.lease.Owner,
		LeaseDuration:      10 * time.Second,
		ObservationTimeout: time.Second,
		BroadcastTimeout:   5 * time.Second,
		RetryDelay:         time.Second,
		PlanningPageSize:   250,
	}
	if _, err := NewSweepWorker(
		fixture.store,
		sharedUnitPlanningStore(t),
		config,
		[]SweepWorkerNetwork{fixture.network},
	); !errors.Is(err, ErrInvalidSweepWorker) {
		t.Fatalf("unsafe callback budget error = %v", err)
	}

	// Without a planning store the lane idles forever, indistinguishable from having nothing to sweep.
	if _, err := NewSweepWorker(
		fixture.store,
		nil,
		SweepWorkerConfig{
			Owner:              fixture.lease.Owner,
			LeaseDuration:      time.Minute,
			ObservationTimeout: time.Second,
			BroadcastTimeout:   time.Second,
			RetryDelay:         time.Second,
			PlanningPageSize:   250,
		},
		[]SweepWorkerNetwork{fixture.network},
	); !errors.Is(err, ErrInvalidSweepWorker) {
		t.Fatalf("missing planning store error = %v", err)
	}

	blockchainID := uuid.New()
	var typedNil *fakeSweepWorkerNode
	if _, err := NewSweepWorkerNetwork(
		blockchainID,
		1,
		"worker-test",
		typedNil,
		testSweepPlanningViews(t, blockchainID, 1, "worker-test"),
	); !errors.Is(err, ErrInvalidSweepWorker) {
		t.Fatalf("typed nil node error = %v", err)
	}
}

func TestSweepWorkerSettleNextScopesToWiredNetworks(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	fixture.store.claimErr = ErrNoPreparation

	if err := fixture.worker.SettleNext(t.Context()); err != nil {
		t.Fatalf("SettleNext() error = %v", err)
	}
	if fixture.store.settleCalls != 1 {
		t.Fatalf("settle calls = %d, want 1", fixture.store.settleCalls)
	}
	if fixture.store.settleOwner != fixture.worker.owner {
		t.Fatalf("settle owner = %q, want %q",
			fixture.store.settleOwner, fixture.worker.owner)
	}
	if len(fixture.store.settleNetworks) != len(fixture.worker.networkIDs) {
		t.Fatalf("settle networks = %v, want %v",
			fixture.store.settleNetworks, fixture.worker.networkIDs)
	}
	for index, network := range fixture.worker.networkIDs {
		if fixture.store.settleNetworks[index] != network {
			t.Fatalf("settle network %d = %s, want %s",
				index, fixture.store.settleNetworks[index], network)
		}
	}
}

func TestSweepWorkerSettleNextTreatsNoWorkAsIdle(t *testing.T) {
	t.Parallel()
	fixture := newSweepWorkerFixture(t)
	fixture.store.claimErr = ErrNoPreparation
	fixture.store.settleErr = ErrNoSweepSettlement

	if err := fixture.worker.SettleNext(t.Context()); err != nil {
		t.Fatalf("SettleNext() with no work error = %v, want nil", err)
	}
}

// The EVM worker marks a run that broadcast or settled a leg, so its lane runs again at once; a run that only linked a
// leg, or found none, marks nothing.
func TestSweepWorkerMarksTheRunsThatMovedALeg(t *testing.T) {
	t.Parallel()
	broadcast := newSweepWorkerFixture(t)
	if moved, err := movedBy(broadcast.worker.ProcessNext); err != nil || !moved {
		t.Fatalf("a run that broadcast the leg marked itself moved %t (%v)", moved, err)
	}
	broadcast.store.claimErr = ErrNoPreparation
	if moved, err := movedBy(broadcast.worker.ProcessNext); err != nil || moved {
		t.Fatalf("a run with no leg to broadcast marked itself moved %t (%v)", moved, err)
	}

	settle := newSweepWorkerFixture(t)
	settle.store.claimErr = ErrNoPreparation
	settle.store.settleResult = SweepSettlementResult{Linked: true, Settled: true}
	if moved, err := movedBy(settle.worker.SettleNext); err != nil || !moved {
		t.Fatalf("a run that settled the leg marked itself moved %t (%v)", moved, err)
	}
	settle.store.settleResult = SweepSettlementResult{Linked: true}
	if moved, err := movedBy(settle.worker.SettleNext); err != nil || moved {
		t.Fatalf("a run that only linked an unconfirmed leg marked itself moved %t (%v)", moved, err)
	}
}
