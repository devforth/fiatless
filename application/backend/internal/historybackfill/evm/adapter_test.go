package evm

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var (
	testBlockchainID = uuid.MustParse("10000000-0000-0000-0000-000000000001")
	testNativeID     = uuid.MustParse("20000000-0000-0000-0000-000000000001")
	testTokenID      = uuid.MustParse("20000000-0000-0000-0000-000000000002")
	testJobID        = uuid.MustParse("30000000-0000-0000-0000-000000000001")
	testDepositID    = uuid.MustParse("50000000-0000-0000-0000-000000000001")
	testWalletID     = uuid.MustParse("60000000-0000-0000-0000-000000000001")
	testCheckpointID = uuid.MustParse("70000000-0000-0000-0000-000000000001")

	testContract = "0x3333333333333333333333333333333333333333"
	testNow      = time.Date(2026, 7, 13, 12, 0, 0, 123000000, time.UTC)
)

const testChainID = 1

type fakeNodeRPC struct {
	headers      map[uint64]*types.Header
	transactions map[common.Hash]*types.Transaction
	receipts     map[common.Hash]*types.Receipt
	failures     map[common.Hash]error
	head         uint64
	calls        atomic.Int64
}

func (n *fakeNodeRPC) BlockNumber(context.Context) (uint64, error) { return n.head, nil }

func (n *fakeNodeRPC) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	if number == nil || !number.IsUint64() {
		return nil, errors.New("unsupported header request")
	}
	header, known := n.headers[number.Uint64()]
	if !known {
		return nil, fmt.Errorf("node has no header %d", number)
	}
	return header, nil
}

func (n *fakeNodeRPC) BlockByNumber(context.Context, *big.Int) (*types.Block, error) {
	return nil, errors.New("historical import must not walk blocks")
}

func (n *fakeNodeRPC) TransactionReceipt(_ context.Context, hash common.Hash) (*types.Receipt, error) {
	if err := n.failures[hash]; err != nil {
		return nil, err
	}
	return n.receipts[hash], nil
}

func (n *fakeNodeRPC) TransactionByHash(_ context.Context, hash common.Hash) (*types.Transaction, bool, error) {
	n.calls.Add(1)
	if err := n.failures[hash]; err != nil {
		return nil, false, err
	}
	transaction, known := n.transactions[hash]
	if !known {
		return nil, false, nil
	}
	return transaction, false, nil
}

type nodeChain struct {
	t         *testing.T
	rpc       *fakeNodeRPC
	chainID   *big.Int
	walletKey *ecdsa.PrivateKey
	otherKey  *ecdsa.PrivateKey
	wallet    common.Address
	other     common.Address
	nonce     uint64
}

func newNodeChain(t *testing.T) *nodeChain {
	t.Helper()
	walletKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	otherKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	rpc := &fakeNodeRPC{
		headers:      make(map[uint64]*types.Header),
		transactions: make(map[common.Hash]*types.Transaction),
		receipts:     make(map[common.Hash]*types.Receipt),
		failures:     make(map[common.Hash]error),
		head:         120,
	}
	for position := uint64(90); position <= 120; position++ {
		rpc.headers[position] = &types.Header{
			ParentHash: common.BigToHash(new(big.Int).SetUint64(position)),
			Number:     new(big.Int).SetUint64(position),
			GasLimit:   30_000_000,
			Time:       1_700_000_000 + position,
			BaseFee:    big.NewInt(9),
		}
	}
	return &nodeChain{
		t: t, rpc: rpc, chainID: big.NewInt(testChainID),
		walletKey: walletKey, otherKey: otherKey,
		wallet: crypto.PubkeyToAddress(walletKey.PublicKey),
		other:  crypto.PubkeyToAddress(otherKey.PublicKey),
	}
}

func (c *nodeChain) blockHash(position uint64) string {
	c.t.Helper()
	header, known := c.rpc.headers[position]
	if !known {
		c.t.Fatalf("no header at %d", position)
	}
	return strings.ToLower(header.Hash().Hex())
}

type includedTransaction struct {
	sender    *ecdsa.PrivateKey
	block     uint64
	index     uint
	recipient common.Address
	value     *big.Int
	succeeded bool
	logs      func(txHash, blockHash common.Hash, block uint64, index uint) []*types.Log
}

func (c *nodeChain) include(included includedTransaction) string {
	c.t.Helper()
	c.nonce++
	transaction, err := types.SignTx(types.NewTx(&types.DynamicFeeTx{
		ChainID: c.chainID, Nonce: c.nonce, GasTipCap: big.NewInt(2), GasFeeCap: big.NewInt(11),
		Gas: 90_000, To: &included.recipient, Value: included.value, Data: []byte{},
	}), types.LatestSignerForChainID(c.chainID), included.sender)
	if err != nil {
		c.t.Fatal(err)
	}
	header, known := c.rpc.headers[included.block]
	if !known {
		c.t.Fatalf("no header at %d", included.block)
	}
	status := types.ReceiptStatusFailed
	if included.succeeded {
		status = types.ReceiptStatusSuccessful
	}
	var logs []*types.Log
	if included.logs != nil && included.succeeded {
		logs = included.logs(transaction.Hash(), header.Hash(), included.block, included.index)
	}
	c.rpc.transactions[transaction.Hash()] = transaction
	c.rpc.receipts[transaction.Hash()] = &types.Receipt{
		Type: transaction.Type(), Status: status, GasUsed: 21_000,
		EffectiveGasPrice: big.NewInt(1_000_000_000), TxHash: transaction.Hash(),
		BlockHash: header.Hash(), BlockNumber: new(big.Int).SetUint64(included.block),
		TransactionIndex: included.index, Logs: logs,
	}
	return strings.ToLower(transaction.Hash().Hex())
}

func transferLog(contract common.Address, from, to common.Address, value *big.Int, logIndex uint) func(common.Hash, common.Hash, uint64, uint) []*types.Log {
	return func(txHash, blockHash common.Hash, block uint64, index uint) []*types.Log {
		return []*types.Log{{
			Address: contract,
			Topics: []common.Hash{
				common.HexToHash(chainevm.ERC20TransferTopic),
				common.BytesToHash(from.Bytes()),
				common.BytesToHash(to.Bytes()),
			},
			Data:        common.LeftPadBytes(value.Bytes(), 32),
			BlockNumber: block, TxHash: txHash, TxIndex: index, BlockHash: blockHash, Index: logIndex,
		}}
	}
}

func (c *nodeChain) source() *chainevm.RPCSource {
	c.t.Helper()
	source, err := chainevm.NewRPCSource(c.rpc, chainevm.RPCSourceConfig{ChainID: c.chainID})
	if err != nil {
		c.t.Fatal(err)
	}
	return source
}

type staticAssetLoader struct {
	snapshot AssetSnapshot
	err      error
	calls    atomic.Int64
}

func (l *staticAssetLoader) LoadHistoryAssets(context.Context, historybackfill.Job) (AssetSnapshot, error) {
	l.calls.Add(1)
	return l.snapshot, l.err
}

// Counts every read; a test that needs an answer sets header.
type countingState struct {
	NodeStateReader
	header func(context.Context) (*types.Header, error)
	reads  atomic.Int64
}

func (s *countingState) HeaderByNumber(ctx context.Context, _ *big.Int) (*types.Header, error) {
	s.reads.Add(1)
	if s.header == nil {
		return nil, errors.New("this test reads no state")
	}
	return s.header(ctx)
}

func testBoundary(t *testing.T, chain *nodeChain) historybackfill.FrozenBoundary {
	t.Helper()
	return historybackfill.FrozenBoundary{
		Position: 100, BlockHash: chain.blockHash(100),
		CheckpointID: testCheckpointID, CheckpointVersion: 9, CheckpointStream: chainevm.Stream,
	}
}

func testJob(t *testing.T, chain *nodeChain) historybackfill.Job {
	t.Helper()
	encoded, err := json.Marshal(testBoundary(t, chain))
	if err != nil {
		t.Fatal(err)
	}
	// A recorded floor, as for an allocated wallet; without it every terminal page is refused.
	floor := int64(0)
	return historybackfill.Job{
		ID: testJobID, DepositWalletID: testDepositID,
		WalletID: testWalletID, BlockchainID: testBlockchainID,
		Address:  strings.ToLower(chain.wallet.Hex()),
		Provider: ProviderNode, Stream: StreamHistory, Generation: 1,
		FrozenUpperBoundary: historybackfill.Boundary(encoded), OpaqueCursor: json.RawMessage(`{}`),
		HistoryFloorPosition: &floor, AttemptCount: 0, MaxAttempts: 5,
		AllowlistRevision: 7, CreatedAt: testNow.Add(-time.Minute),
	}
}

// No database: each test here ends before the adapter's first query.
func testAdapter(t *testing.T, chain *nodeChain, snapshot AssetSnapshot, state NodeStateReader) (*Adapter, *staticAssetLoader) {
	t.Helper()
	loader := &staticAssetLoader{snapshot: snapshot}
	adapter, err := NewAdapter(testBlockchainID, new(gorm.DB), state, chain.source(), loader)
	if err != nil {
		t.Fatalf("new adapter: %v", err)
	}
	adapter.now = func() time.Time { return testNow }
	return adapter, loader
}

func testSnapshot() AssetSnapshot {
	native := chainevm.Asset{ChainAssetID: testNativeID, Decimals: 18}
	return AssetSnapshot{
		Revision: 7, Native: &native, NativeRequested: true,
		Tokens: map[string]chainevm.Asset{testContract: {ChainAssetID: testTokenID, Decimals: 6}},
	}
}

// As FetchPage reads the scanner's unlinked records: the relink and its classification.
func relink(
	t *testing.T, adapter *Adapter, chain *nodeChain, hashes ...string,
) ([]canonical.Transaction, []canonical.BlockReference, error) {
	t.Helper()
	transactions, read, err := adapter.importCandidates(
		context.Background(), testJob(t, chain), testBoundary(t, chain), testSnapshot(), hashes)
	if err != nil {
		return nil, nil, historybackfill.Classify(context.Background(), "history_evm", err, sentinels...)
	}
	return transactions, read, nil
}

func safeFailure(t *testing.T, err error) *historybackfill.SafeError {
	t.Helper()
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) {
		t.Fatalf("error %T %v is not SafeError", err, err)
	}
	return safe
}

func findEffect(t *testing.T, transactions []canonical.Transaction, kind models.ChainEffectKind, address string, asset uuid.UUID) canonical.Effect {
	t.Helper()
	for _, transaction := range transactions {
		for _, event := range transaction.Events {
			for _, effect := range event.Effects {
				if effect.Kind == kind && effect.ChainAssetID == asset && strings.EqualFold(effect.Address, address) {
					return effect
				}
			}
		}
	}
	t.Fatalf("no %s effect of %s for %s in %+v", kind, asset, address, transactions)
	return canonical.Effect{}
}

// One walk: a native and a token record of the wallet relink together, each written from the node's receipt.
func TestOneRelinkWritesTheNodesNativeAndTokenValues(t *testing.T) {
	chain := newNodeChain(t)
	native := chain.include(includedTransaction{
		sender: chain.otherKey, block: 99, index: 3,
		recipient: chain.wallet, value: big.NewInt(7), succeeded: true,
	})
	contract := common.HexToAddress(testContract)
	token := chain.include(includedTransaction{
		sender: chain.otherKey, block: 100, index: 2, recipient: contract,
		value: big.NewInt(0), succeeded: true,
		logs: transferLog(contract, chain.other, chain.wallet, big.NewInt(1_250_000), 5),
	})
	adapter, _ := testAdapter(t, chain, testSnapshot(), &countingState{})

	transactions, _, err := relink(t, adapter, chain, native, token)
	if err != nil {
		t.Fatalf("relink: %v", err)
	}
	if len(transactions) != 2 {
		t.Fatalf("relinked %d transactions, want the native and the token one: %+v", len(transactions), transactions)
	}
	first := transactions[0]
	if first.TxHash != native || first.Block.Position != 99 || first.Block.Hash != chain.blockHash(99) ||
		first.TransactionIndex != 3 || first.SenderAddress == nil ||
		!strings.EqualFold(*first.SenderAddress, chain.other.Hex()) {
		t.Fatalf("native record = %+v, want the node's block 99, index 3 and sender", first)
	}
	if credit := findEffect(t, transactions, models.ChainEffectKindBalanceDelta, chain.wallet.Hex(), testNativeID); credit.RawAmount != "7" {
		t.Fatalf("native credit = %q, want the node's 7 wei", credit.RawAmount)
	}
	if fee := findEffect(t, transactions, models.ChainEffectKindFee, chain.other.Hex(), testNativeID); fee.RawAmount != "-21000000000000" {
		t.Fatalf("fee = %q, want the node receipt's gasUsed x effectiveGasPrice", fee.RawAmount)
	}
	if credit := findEffect(t, transactions, models.ChainEffectKindBalanceDelta, chain.wallet.Hex(), testTokenID); credit.RawAmount != "1250000" {
		t.Fatalf("token credit = %q, want the node receipt's 1250000", credit.RawAmount)
	}
	wantKey := "evm:" + token + ":erc20:" + strings.ToLower(testContract) + ":5"
	var keys []string
	for _, event := range transactions[1].Events {
		keys = append(keys, event.EventKey)
	}
	if !strings.Contains(strings.Join(keys, " "), wantKey) {
		t.Fatalf("token event keys %v, want the node log index in %q", keys, wantKey)
	}
}

// A reverted transfer names the wallet nowhere, so nothing is relinked; its block is still fenced (W4-MC4).
func TestARelinkedTransactionThatMovesNothingStillNamesItsBlock(t *testing.T) {
	chain := newNodeChain(t)
	hash := chain.include(includedTransaction{
		sender: chain.otherKey, block: 99, index: 0,
		recipient: chain.wallet, value: big.NewInt(5_000_000), succeeded: false,
	})
	adapter, _ := testAdapter(t, chain, testSnapshot(), &countingState{})

	transactions, read, err := relink(t, adapter, chain, hash)
	if err != nil {
		t.Fatalf("relink: %v", err)
	}
	if len(transactions) != 0 {
		t.Fatalf("a reverted transfer was relinked: %+v", transactions)
	}
	if want := []canonical.BlockReference{{Position: 99, Hash: chain.blockHash(99)}}; !reflect.DeepEqual(read, want) {
		t.Fatalf("read %+v, want the skipped transaction's block %+v", read, want)
	}
}

func TestMissingCanonicalEvidenceFailsTheRelink(t *testing.T) {
	for _, test := range []struct {
		name      string
		break_    func(*nodeChain, common.Hash)
		code      string
		retryable bool
	}{
		// Retryable on purpose: a pruned or lagging node looks the same from here.
		{name: "node has never seen the transaction", retryable: true, code: "history_evm_provider_unavailable",
			break_: func(chain *nodeChain, hash common.Hash) { delete(chain.rpc.transactions, hash) }},
		{name: "node call fails", retryable: true, code: "history_evm_provider_unavailable",
			break_: func(chain *nodeChain, hash common.Hash) {
				chain.rpc.failures[hash] = &net.DNSError{Err: "connection reset", IsTemporary: true}
			}},
		{name: "receipt is missing", retryable: true, code: "history_evm_provider_unavailable",
			break_: func(chain *nodeChain, hash common.Hash) { delete(chain.rpc.receipts, hash) }},
		// What a node answers mid-reorg, reading the receipt and header either side of the switch.
		{name: "receipt block is not canonical at that height", retryable: true, code: "history_evm_provider_unavailable",
			break_: func(chain *nodeChain, hash common.Hash) {
				orphaned := *chain.rpc.receipts[hash]
				orphaned.BlockHash = common.HexToHash("0xdead")
				chain.rpc.receipts[hash] = &orphaned
			}},
		// The same answer every attempt.
		{name: "answer past the client's ceiling", code: "history_evm_response_too_large",
			break_: func(chain *nodeChain, hash common.Hash) {
				chain.rpc.failures[hash] = fmt.Errorf("read: %w", httpclient.ErrResponseTooLarge)
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			chain := newNodeChain(t)
			hash := chain.include(includedTransaction{
				sender: chain.otherKey, block: 99, index: 0,
				recipient: chain.wallet, value: big.NewInt(9), succeeded: true,
			})
			test.break_(chain, common.HexToHash(hash))
			adapter, _ := testAdapter(t, chain, testSnapshot(), &countingState{})
			transactions, _, err := relink(t, adapter, chain, hash)
			if err == nil {
				t.Fatalf("missing canonical evidence relinked %+v", transactions)
			}
			if safe := safeFailure(t, err); safe.Retryable != test.retryable || safe.Code != test.code {
				t.Fatalf("failure = %s retryable=%v, want %s retryable=%v (%v)",
					safe.Code, safe.Retryable, test.code, test.retryable, err)
			}
		})
	}
}

// History owns the boundary block inclusive; above it, or at it with another hash, the node is refused for good.
func TestTheFrozenBoundaryIsEnforcedOnNodeEvidence(t *testing.T) {
	chain := newNodeChain(t)
	atBoundary := chain.include(includedTransaction{
		sender: chain.otherKey, block: 100, index: 0,
		recipient: chain.wallet, value: big.NewInt(9), succeeded: true,
	})
	adapter, _ := testAdapter(t, chain, testSnapshot(), &countingState{})
	transactions, _, err := relink(t, adapter, chain, atBoundary)
	if err != nil || len(transactions) != 1 || transactions[0].Block.Position != 100 {
		t.Fatalf("the boundary block's own transaction = %+v, %v; live scanning has passed it, so only history "+
			"links it", transactions, err)
	}

	above := chain.include(includedTransaction{
		sender: chain.otherKey, block: 101, index: 0,
		recipient: chain.wallet, value: big.NewInt(9), succeeded: true,
	})
	if _, _, err := relink(t, adapter, chain, above); err == nil || safeFailure(t, err).Retryable {
		t.Fatalf("a transaction above the frozen boundary = %v, want a permanent refusal", err)
	}

	reorged := chain.include(includedTransaction{
		sender: chain.otherKey, block: 100, index: 1,
		recipient: chain.wallet, value: big.NewInt(9), succeeded: true,
	})
	boundary := testBoundary(t, chain)
	boundary.BlockHash = "0x" + strings.Repeat("bd", 32)
	_, _, err = adapter.importCandidates(context.Background(), testJob(t, chain), boundary, testSnapshot(),
		[]string{reorged})
	if err == nil || !strings.Contains(err.Error(), "frozen boundary has a different hash") || safeFailure(t, err).Retryable {
		t.Fatalf("a transaction at a boundary the node replaced = %v, want the permanent boundary hash refusal", err)
	}
}

// Each refusal lands before any read: a retry reads the same frozen job.
func TestAFetchRefusesAnInvalidJobBeforeAnyRead(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*historybackfill.Job, *AssetSnapshot)
		code   string
	}{
		{name: "another stream", code: "history_evm_capability_mismatch",
			mutate: func(job *historybackfill.Job, _ *AssetSnapshot) { job.Stream = "evm_txlist" }},
		{name: "malformed cursor", code: "history_evm_invalid_cursor",
			mutate: func(job *historybackfill.Job, _ *AssetSnapshot) {
				job.OpaqueCursor = json.RawMessage(`{"version":1,"page":1}`)
			}},
		{name: "another allowlist revision", code: "history_evm_asset_snapshot_invalid",
			mutate: func(_ *historybackfill.Job, snapshot *AssetSnapshot) { snapshot.Revision++ }},
		{name: "no requested asset", code: "history_evm_asset_snapshot_invalid",
			mutate: func(_ *historybackfill.Job, snapshot *AssetSnapshot) {
				snapshot.NativeRequested, snapshot.Tokens = false, nil
			}},
	} {
		t.Run(test.name, func(t *testing.T) {
			chain := newNodeChain(t)
			job, snapshot := testJob(t, chain), testSnapshot()
			test.mutate(&job, &snapshot)
			state := &countingState{}
			adapter, _ := testAdapter(t, chain, snapshot, state)
			_, err := adapter.FetchPage(context.Background(), job)
			if safe := safeFailure(t, err); safe.Retryable || safe.Code != test.code {
				t.Fatalf("failure = %+v, want a permanent %s", safe, test.code)
			}
			if chain.rpc.calls.Load() != 0 || state.reads.Load() != 0 {
				t.Fatalf("the node was asked %d transactions and %d states", chain.rpc.calls.Load(), state.reads.Load())
			}
		})
	}
}

// The two halves differ only in HistoryFloorPosition.
func TestAWalletWithNoRecordedFloorIsNeverCertified(t *testing.T) {
	chain := newNodeChain(t)
	reached := errors.New("the proof reached the node")
	state := &countingState{header: func(context.Context) (*types.Header, error) { return nil, reached }}
	adapter, _ := testAdapter(t, chain, testSnapshot(), state)
	relinked := testJob(t, chain)
	relinked.OpaqueCursor = json.RawMessage(`{"relinked":true}`)
	if _, err := adapter.FetchPage(context.Background(), relinked); !errors.Is(err, reached) {
		t.Fatalf("an allocated wallet's proof = %v, want it to read the node; the refusal below would prove nothing", err)
	}

	enrolled := relinked
	enrolled.HistoryFloorPosition = nil
	reads := state.reads.Load()
	page, err := adapter.FetchPage(context.Background(), enrolled)
	if err == nil {
		t.Fatalf("a wallet with no recorded floor was certified complete: %+v", page)
	}
	if safe := safeFailure(t, err); safe.Retryable || safe.Code != "history_evm_untrusted_floor" {
		t.Fatalf("failure = %+v, want a permanent history_evm_untrusted_floor: retrying would ask the same "+
			"unanswerable question forever and sit at 'running' instead of reaching an operator", safe)
	}
	if got := state.reads.Load() - reads; got != 0 {
		t.Fatalf("the node was read %d times for a wallet that cannot be certified either way", got)
	}
}

func TestCancellationDoesNotConsumeAnAttempt(t *testing.T) {
	chain := newNodeChain(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The worker is shutting down while this read is in flight.
	state := &countingState{header: func(ctx context.Context) (*types.Header, error) {
		cancel()
		return nil, ctx.Err()
	}}
	adapter, _ := testAdapter(t, chain, testSnapshot(), state)
	job := testJob(t, chain)
	job.OpaqueCursor = json.RawMessage(`{"relinked":true}`)
	if _, err := adapter.FetchPage(ctx, job); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want the cancellation to reach the worker's own errors.Is(context.Canceled) check unbroken", err)
	}
}

func TestTheAdapterServesOneNodeStreamAndRefusesMissingParts(t *testing.T) {
	chain := newNodeChain(t)
	loader, state, db := &staticAssetLoader{}, &countingState{}, new(gorm.DB)
	adapter, err := NewAdapter(testBlockchainID, db, state, chain.source(), loader)
	if err != nil {
		t.Fatal(err)
	}
	if want := (historybackfill.AdapterKey{
		BlockchainID: testBlockchainID, Provider: ProviderNode, Stream: StreamHistory,
	}); adapter.Key() != want {
		t.Fatalf("key = %+v, want %+v", adapter.Key(), want)
	}
	for name, compose := range map[string]func() (*Adapter, error){
		"network":  func() (*Adapter, error) { return NewAdapter(uuid.Nil, db, state, chain.source(), loader) },
		"database": func() (*Adapter, error) { return NewAdapter(testBlockchainID, nil, state, chain.source(), loader) },
		"state":    func() (*Adapter, error) { return NewAdapter(testBlockchainID, db, nil, chain.source(), loader) },
		"node":     func() (*Adapter, error) { return NewAdapter(testBlockchainID, db, state, nil, loader) },
		"assets":   func() (*Adapter, error) { return NewAdapter(testBlockchainID, db, state, chain.source(), nil) },
	} {
		if _, err := compose(); err == nil || !strings.Contains(err.Error(), "EVM history requires") {
			t.Fatalf("history composed without its %s: %v", name, err)
		}
	}
}
