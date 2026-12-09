package evmoutbound

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
)

type fakeOutboundNode struct {
	nonce     uint64
	gasPrice  *big.Int
	gasTip    *big.Int
	gasLimit  uint64
	header    *types.Header
	calls     []ethereum.CallMsg
	lookups   []common.Hash
	sent      [][]byte
	found     *types.Transaction
	pending   bool
	lookupErr error
	sendErr   error
	// eth_getTransactionCount at pending fails.
	pendingErr error
	// The treasury; nil funds every fixture payout.
	native, tokens *big.Int
	// Native held at these addresses, read before native: a gas top-up's deposit.
	deposits            map[common.Address]*big.Int
	nativeErr, tokenErr error
	// Its token balance at the head header's block; nil reads tokens.
	headTokens   *big.Int
	headTokenErr error
	balanceReads []balanceRead
	callBlocks   []common.Hash
	// How the node answers every eth_call transfer; nil answers as its estimate would.
	callErr     error
	estimateErr error
	// How the node answers one estimate; nil, or a nil answer, estimates as below.
	refuse func(call ethereum.CallMsg) error
	// The treasury nonce eth_getTransactionCount reports at the block it names; noncesAt overrides it per block.
	canonicalNonce uint64
	noncesAt       map[common.Hash]uint64
	nonceErr       error
	nonceReads     []gethrpc.BlockNumberOrHash
	// The head read fails, or answers nothing at all.
	headerErr error
	noHeader  bool
}

func (n *fakeOutboundNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if method == "eth_call" && len(args) == 2 {
		// A token transfer at a canonical block, answered as its estimate is.
		call, isCall := args[0].(map[string]any)
		selector, isSelector := args[1].(gethrpc.BlockNumberOrHash)
		from, _ := call["from"].(common.Address)
		to, _ := call["to"].(*common.Address)
		input, _ := call["input"].(hexutil.Bytes)
		if !isCall || !isSelector || selector.BlockHash == nil || !selector.RequireCanonical || to == nil {
			return errors.New("fake outbound node answers eth_call only for a transfer at a canonical block hash")
		}
		n.callBlocks = append(n.callBlocks, *selector.BlockHash)
		transfer := ethereum.CallMsg{From: from, To: to, Value: new(big.Int), Data: input}
		if n.callErr != nil {
			n.calls = append(n.calls, transfer)
			return n.callErr
		}
		_, err := n.EstimateGas(ctx, transfer)
		return err
	}
	if method != "eth_getTransactionCount" || len(args) != 2 {
		return errors.New("fake outbound node answers only eth_getTransactionCount and eth_call")
	}
	selector, ok := args[1].(gethrpc.BlockNumberOrHash)
	if !ok {
		return errors.New("the nonce was not read at a block selector")
	}
	n.nonceReads = append(n.nonceReads, selector)
	if n.nonceErr != nil {
		return n.nonceErr
	}
	nonce := hexutil.Uint64(n.canonicalNonce)
	if selector.BlockHash != nil {
		if at, ok := n.noncesAt[*selector.BlockHash]; ok {
			nonce = hexutil.Uint64(at)
		}
	}
	*(result.(**hexutil.Uint64)) = &nonce
	return nil
}

type balanceRead struct {
	account, contract common.Address
	block             common.Hash
}

var fundedTreasury = new(big.Int).Exp(big.NewInt(10), big.NewInt(30), nil)

func (n *fakeOutboundNode) BalanceAtCanonicalHash(
	_ context.Context, account common.Address, block common.Hash,
) (*big.Int, error) {
	n.balanceReads = append(n.balanceReads, balanceRead{account: account, block: block})
	if held, ok := n.deposits[account]; ok {
		return new(big.Int).Set(held), n.nativeErr
	}
	if n.native == nil {
		return fundedTreasury, n.nativeErr
	}
	return new(big.Int).Set(n.native), n.nativeErr
}

func (n *fakeOutboundNode) ERC20BalanceAtCanonicalHash(
	_ context.Context, account, contract common.Address, block common.Hash,
) (*big.Int, error) {
	n.balanceReads = append(n.balanceReads, balanceRead{account: account, contract: contract, block: block})
	if head, _ := n.HeaderByNumber(context.Background(), nil); head != nil && block == head.Hash() &&
		(n.headTokens != nil || n.headTokenErr != nil) {
		return n.headTokens, n.headTokenErr
	}
	if n.tokens == nil {
		return fundedTreasury, n.tokenErr
	}
	return new(big.Int).Set(n.tokens), n.tokenErr
}

func (n *fakeOutboundNode) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return n.nonce, n.pendingErr
}

func (n *fakeOutboundNode) SuggestGasPrice(context.Context) (*big.Int, error) {
	return new(big.Int).Set(n.gasPrice), nil
}

// As geth does: no estimate for a value above the treasury's balance or a token transfer above its tokens.
func (n *fakeOutboundNode) EstimateGas(_ context.Context, call ethereum.CallMsg) (uint64, error) {
	n.calls = append(n.calls, call)
	if n.estimateErr != nil {
		return 0, n.estimateErr
	}
	if n.refuse != nil {
		if err := n.refuse(call); err != nil {
			return 0, err
		}
	}
	native, tokens := fundedTreasury, fundedTreasury
	if n.native != nil {
		native = n.native
	}
	if n.tokens != nil {
		tokens = n.tokens
	}
	if call.Value != nil && call.Value.Cmp(native) > 0 {
		return 0, errors.New("insufficient funds for transfer")
	}
	if len(call.Data) == 4+32+32 && new(big.Int).SetBytes(call.Data[4+32:]).Cmp(tokens) > 0 {
		return 0, errors.New("execution reverted: ERC20: transfer amount exceeds balance")
	}
	if n.gasLimit == 0 {
		return 21_000, nil
	}
	return n.gasLimit, nil
}

func (n *fakeOutboundNode) SuggestGasTipCap(context.Context) (*big.Int, error) {
	if n.gasTip == nil {
		return big.NewInt(1_000_000_000), nil
	}
	return new(big.Int).Set(n.gasTip), nil
}

func (n *fakeOutboundNode) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	if n.headerErr != nil || n.noHeader {
		return nil, n.headerErr
	}
	if n.header == nil {
		return &types.Header{Number: big.NewInt(1)}, nil
	}
	return types.CopyHeader(n.header), nil
}

func (n *fakeOutboundNode) TransactionByHash(
	_ context.Context,
	hash common.Hash,
) (*types.Transaction, bool, error) {
	n.lookups = append(n.lookups, hash)
	if n.lookupErr != nil {
		return nil, false, n.lookupErr
	}
	if n.found == nil {
		return nil, false, ethereum.NotFound
	}
	return n.found, n.pending, nil
}

// Returns the real hash: AcceptBroadcast requires it to match the locally computed one.
func (n *fakeOutboundNode) SendRawTransaction(_ context.Context, wire []byte) (common.Hash, error) {
	n.sent = append(n.sent, wire)
	if n.sendErr != nil {
		return common.Hash{}, n.sendErr
	}
	var tx types.Transaction
	if err := tx.UnmarshalBinary(wire); err != nil {
		return common.Hash{}, err
	}
	return tx.Hash(), nil
}

func testOutboundPolicy() NetworkPolicy {
	return NetworkPolicy{
		GasHeadroomBPS: 12_000, BaseFeeHeadroomBPS: 20_000,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 12_500,
		FastFeeMultiplierBPS: 15_000, MaximumGasLimit: 500_000,
		MaximumFeePerGasAtomic: big.NewInt(200_000_000_000),
		MaximumTotalFeeAtomic:  big.NewInt(100_000_000_000_000_000),
	}
}

func nativeWorker(t *testing.T, fixture preparationFixture, node NodeRPC) *Worker {
	t.Helper()
	worker, err := newWorker(fixture.store, "evm-outbound-worker", 2*time.Minute, time.Second,
		map[uuid.UUID]Network{
			fixture.blockchainID: {
				Provider: preparationProviderID,
				Node:     node,
				Signer:   testWallet(t, strings.Repeat("1", 64)),
				Policy:   testOutboundPolicy(),
			},
		})
	if err != nil {
		t.Fatalf("new worker: %v", err)
	}
	return worker
}

func count(t *testing.T, fixture preparationFixture, model any, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := fixture.db.Model(model).Where(query, args...).Count(&n).Error; err != nil {
		t.Fatalf("count %T: %v", model, err)
	}
	return n
}

func TestWorkerProcessNextBroadcastsNativeWithdrawal(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{nonce: 0, gasPrice: big.NewInt(1_000_000_000)}
	worker := nativeWorker(t, fixture, node)

	if err := worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("process next: %v", err)
	}

	var wd models.Withdrawal
	if err := fixture.db.First(&wd, "id = ?", withdrawalID).Error; err != nil {
		t.Fatal(err)
	}
	if wd.Status != models.WithdrawalStatusBroadcast {
		t.Fatalf("withdrawal status = %s, want broadcast", wd.Status)
	}
	if len(node.sent) != 1 {
		t.Fatalf("node broadcasts = %d, want 1", len(node.sent))
	}
	if got := count(t, fixture, &SignedTransactionIntent{}, "withdrawal_id = ?", withdrawalID); got != 1 {
		t.Fatalf("signed intents = %d, want 1", got)
	}
	if got := count(t, fixture, &EVMNonceAllocation{}, "withdrawal_id = ?", withdrawalID); got != 1 {
		t.Fatalf("nonce allocations = %d, want 1", got)
	}
	if got := count(t, fixture, &OutboundBroadcastAttempt{}, "withdrawal_id = ? AND status = 'accepted'", withdrawalID); got != 1 {
		t.Fatalf("accepted broadcast attempts = %d, want 1", got)
	}
}

func TestWorkerProcessNextIdleIsNoop(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	node := &fakeOutboundNode{nonce: 0, gasPrice: big.NewInt(1_000_000_000)}
	if err := nativeWorker(t, fixture, node).ProcessNext(t.Context()); err != nil {
		t.Fatalf("idle process next: %v", err)
	}
	if len(node.sent) != 0 {
		t.Fatal("idle worker broadcast a transaction")
	}
}

func TestWorkerProcessNextDoesNotClaimUnwiredNetwork(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{nonce: 0, gasPrice: big.NewInt(1_000_000_000)}
	worker, err := newWorker(fixture.store, "evm-outbound-worker", 2*time.Minute, time.Second,
		map[uuid.UUID]Network{
			uuid.New(): {
				Provider: preparationProviderID,
				Node:     node,
				Signer:   testWallet(t, strings.Repeat("1", 64)),
				Policy:   testOutboundPolicy(),
			},
		})
	if err != nil {
		t.Fatalf("new worker: %v", err)
	}

	if err := worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("process next: %v", err)
	}
	var withdrawal models.Withdrawal
	if err := fixture.db.First(&withdrawal, "id = ?", withdrawalID).Error; err != nil {
		t.Fatal(err)
	}
	if withdrawal.Status != models.WithdrawalStatusQueued || withdrawal.AttemptCount != 0 {
		t.Fatalf("unwired withdrawal state = %s/%d, want queued/0", withdrawal.Status, withdrawal.AttemptCount)
	}
	if len(node.sent) != 0 {
		t.Fatal("worker sent a withdrawal for an unwired network")
	}
}

func TestWorkerProcessNextBroadcastsERC20WithEstimatedDynamicFee(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	node := &fakeOutboundNode{
		nonce: 7, gasPrice: big.NewInt(1_000_000_000), gasTip: big.NewInt(1_000_000_000),
		gasLimit: 60_000,
		header:   &types.Header{Number: big.NewInt(100), BaseFee: big.NewInt(2_000_000_000)},
	}
	seedNonceCursor(t, fixture, node.nonce)

	if err := nativeWorker(t, fixture, node).ProcessNext(t.Context()); err != nil {
		t.Fatalf("process ERC-20 withdrawal: %v", err)
	}
	// The payout's transfer, then the same into an address that holds none of the token.
	if len(node.calls) != 2 || node.calls[0].To == nil ||
		strings.ToLower(node.calls[0].To.Hex()) != storeContract || len(node.calls[0].Data) != 68 ||
		*node.calls[1].To != *node.calls[0].To || string(node.calls[1].Data[16:36]) == string(node.calls[0].Data[16:36]) {
		t.Fatalf("ERC-20 estimate call = %#v", node.calls)
	}
	if node.calls[0].Value == nil || node.calls[0].Value.Sign() != 0 {
		t.Fatalf("ERC-20 estimate call value = %v, want zero", node.calls[0].Value)
	}
	if len(node.sent) != 1 {
		t.Fatalf("ERC-20 node broadcasts = %d, want 1", len(node.sent))
	}
	var transaction types.Transaction
	if err := transaction.UnmarshalBinary(node.sent[0]); err != nil {
		t.Fatalf("decode ERC-20 transaction: %v", err)
	}
	// 60,000 plus one storage write from zero, above the 72,000 the headroom alone gives.
	if transaction.Type() != types.DynamicFeeTxType || transaction.Gas() != 82_100 || transaction.Nonce() != 7 {
		t.Fatalf("ERC-20 transaction type/gas/nonce = %d/%d/%d", transaction.Type(), transaction.Gas(), transaction.Nonce())
	}
	var withdrawal models.Withdrawal
	if err := fixture.db.First(&withdrawal, "id = ?", withdrawalID).Error; err != nil {
		t.Fatal(err)
	}
	if withdrawal.Status != models.WithdrawalStatusBroadcast {
		t.Fatalf("ERC-20 withdrawal status = %s, want broadcast", withdrawal.Status)
	}
}

func TestWorkerProcessNextRequeuesFeeAboveConfiguredCeiling(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{nonce: 0, gasPrice: big.NewInt(500_000_000_000), gasLimit: 21_000}

	if err := nativeWorker(t, fixture, node).ProcessNext(t.Context()); err != nil {
		t.Fatalf("process capped withdrawal: %v", err)
	}
	// A price past the ceiling is back-pressure: requeued with its attempt refunded.
	var withdrawal models.Withdrawal
	if err := fixture.db.First(&withdrawal, "id = ?", withdrawalID).Error; err != nil {
		t.Fatal(err)
	}
	if withdrawal.Status != models.WithdrawalStatusQueued || withdrawal.AttemptCount != 0 {
		t.Fatalf("capped withdrawal state = %s/%d, want queued/0", withdrawal.Status, withdrawal.AttemptCount)
	}
	if len(node.sent) != 0 {
		t.Fatal("fee-capped withdrawal reached network send")
	}
}

func TestWorkerProcessNextFailedSendPersistsEvidenceForReconciliation(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{nonce: 0, gasPrice: big.NewInt(1_000_000_000), sendErr: errors.New("rpc timeout")}
	worker := nativeWorker(t, fixture, node)

	if err := worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("process next with failing send: %v", err)
	}
	if len(node.sent) != 1 {
		t.Fatalf("send attempts = %d, want 1", len(node.sent))
	}
	if got := count(t, fixture, &SignedTransactionIntent{}, "withdrawal_id = ?", withdrawalID); got != 1 {
		t.Fatalf("signed intents = %d, want 1 (evidence must survive a failed send)", got)
	}
	if got := count(t, fixture, &OutboundReconciliationCase{}, "withdrawal_id = ?", withdrawalID); got != 1 {
		t.Fatalf("reconciliation cases = %d, want 1", got)
	}
}

// The scanner the fixtures stand for follows one block of reorg: a proof sits two blocks below the tip.
const testReorgDepth = 1

func newWorker(store *Store, owner string, leaseDuration, retryDelay time.Duration, networks map[uuid.UUID]Network) (*Worker, error) {
	observationTimeout := defaultOutboundObservationTimeout
	if halfLease := leaseDuration / 2; halfLease < observationTimeout {
		observationTimeout = halfLease
	}
	return NewWorkerWithConfig(store, WorkerConfig{
		Owner: owner, LeaseDuration: leaseDuration, ObservationTimeout: observationTimeout,
		BroadcastTimeout: defaultOutboundBroadcastTimeout, RetryDelay: retryDelay, ReorgDepth: testReorgDepth,
	}, networks)
}
