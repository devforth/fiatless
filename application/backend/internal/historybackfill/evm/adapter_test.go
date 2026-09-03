package evm

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/pkg/services/etherscan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

var (
	testBlockchainID = uuid.MustParse("10000000-0000-0000-0000-000000000001")
	testNativeID     = uuid.MustParse("20000000-0000-0000-0000-000000000001")
	testTokenID      = uuid.MustParse("20000000-0000-0000-0000-000000000002")
	testJobID        = uuid.MustParse("30000000-0000-0000-0000-000000000001")
	testProjectID    = uuid.MustParse("40000000-0000-0000-0000-000000000001")
	testDepositID    = uuid.MustParse("50000000-0000-0000-0000-000000000001")
	testWalletID     = uuid.MustParse("60000000-0000-0000-0000-000000000001")
	testCheckpointID = uuid.MustParse("70000000-0000-0000-0000-000000000001")

	testContract = "0x3333333333333333333333333333333333333333"
	testNow      = time.Date(2026, 7, 13, 12, 0, 0, 123000000, time.UTC)

	// Two block hashes that are not any real header's, used by tests that only
	// need two distinguishable 32-byte values.
	testBlock99  = "0x" + strings.Repeat("b", 64)
	testBlock100 = "0x" + strings.Repeat("c", 64)
)

const testChainID = 1

// fakeNodeRPC is the external node boundary and nothing else. It is wrapped in
// a real chainevm.RPCSource, so these tests exercise the production canonical
// reader rather than a hand-written stand-in for it.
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

// nodeChain builds the chain both this adapter and the live scanner would read.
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

// include mines one transaction into the fake node exactly as a node would
// serve it: a signed transaction plus a receipt whose logs carry the real
// block-wide log index.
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

type staticTraceSource struct {
	traces map[string][]NativeTrace
	err    error
	calls  atomic.Int64
}

func (s *staticTraceSource) NativeTraces(_ context.Context, hash string) ([]NativeTrace, error) {
	s.calls.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	return s.traces[hash], nil
}

type terminalVerifierStub struct {
	name   string
	verify func(context.Context, TerminalVerificationRequest) (TerminalEvidence, error)
	calls  atomic.Int64
}

func (v *terminalVerifierStub) Name() string {
	if v == nil {
		return ""
	}
	return v.name
}

func (v *terminalVerifierStub) VerifyTerminal(
	ctx context.Context,
	request TerminalVerificationRequest,
) (TerminalEvidence, error) {
	v.calls.Add(1)
	return v.verify(ctx, request)
}

func acceptingTerminalVerifier() *terminalVerifierStub {
	return &terminalVerifierStub{
		name: "test_indexed_through",
		verify: func(_ context.Context, request TerminalVerificationRequest) (TerminalEvidence, error) {
			return TerminalEvidence{
				Verifier: "test_indexed_through", Provider: request.Provider,
				ChainID: request.ChainID, IndexedThrough: request.FrozenPosition,
				BoundaryHash: request.FrozenBlockHash,
			}, nil
		},
	}
}

func testBoundary(t *testing.T, chain *nodeChain) historybackfill.Boundary {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"position": 100, "block_hash": chain.blockHash(100),
		"checkpoint_id": testCheckpointID, "checkpoint_version": 9,
		"checkpoint_stream": "live:evm:canonical:v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return historybackfill.Boundary(encoded)
}

func testJob(t *testing.T, chain *nodeChain, stream string) historybackfill.Job {
	t.Helper()
	// A wallet THIS deployment allocated, which is the ordinary case: it carries a
	// recorded floor, so the ascending walk's lower bound is empty by construction
	// and a terminal page may be certified. The wallet without one has its own
	// test — a fixture that omitted the floor would make every case below assert
	// that refusal instead of what it was written for.
	floor := int64(0)
	return historybackfill.Job{
		ID: testJobID, ProjectID: testProjectID, DepositWalletID: testDepositID,
		WalletID: testWalletID, BlockchainID: testBlockchainID,
		Address:  strings.ToLower(chain.wallet.Hex()),
		Provider: ProviderEtherscanV2, Stream: stream, Generation: 1,
		FrozenUpperBoundary: testBoundary(t, chain), OpaqueCursor: json.RawMessage(`{}`),
		HistoryFloorPosition: &floor,
		AllowlistRevision:    7, CreatedAt: testNow.Add(-time.Minute),
	}
}

func testAdapter(
	t *testing.T,
	chain *nodeChain,
	stream string,
	pageSize int,
	snapshot AssetSnapshot,
	handler http.HandlerFunc,
) (*Adapter, *staticAssetLoader) {
	t.Helper()
	return testAdapterWith(t, chain, stream, pageSize, snapshot, acceptingTerminalVerifier(), nil, handler)
}

func testAdapterWithVerifier(
	t *testing.T,
	chain *nodeChain,
	stream string,
	pageSize int,
	snapshot AssetSnapshot,
	verifier TerminalVerifier,
	handler http.HandlerFunc,
) (*Adapter, *staticAssetLoader) {
	t.Helper()
	return testAdapterWith(t, chain, stream, pageSize, snapshot, verifier, nil, handler)
}

func testAdapterWith(
	t *testing.T,
	chain *nodeChain,
	stream string,
	pageSize int,
	snapshot AssetSnapshot,
	verifier TerminalVerifier,
	traces TraceSource,
	handler http.HandlerFunc,
) (*Adapter, *staticAssetLoader) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	loader := &staticAssetLoader{snapshot: snapshot}
	adapters, err := NewAdapters(
		testBlockchainID, testChainID, etherscan.NewClient(server.URL, "secret-key", 0, nil),
		chain.source(), loader, Config{
			PageSize: pageSize, TerminalVerifier: verifier, TraceSource: traces,
		},
	)
	if err != nil {
		t.Fatalf("new adapters: %v", err)
	}
	for _, candidate := range adapters {
		if candidate.Key().Stream == stream {
			adapter := candidate.(*Adapter)
			adapter.now = func() time.Time { return testNow }
			return adapter, loader
		}
	}
	t.Fatalf("stream %s not registered", stream)
	return nil, nil
}

func nativeSnapshot() AssetSnapshot {
	native := chainevm.Asset{ChainAssetID: testNativeID, Decimals: 18}
	return AssetSnapshot{Revision: 7, Native: &native, Tokens: map[string]chainevm.Asset{}}
}

func tokenSnapshot() AssetSnapshot {
	native := chainevm.Asset{ChainAssetID: testNativeID, Decimals: 18}
	return AssetSnapshot{
		Revision: 7,
		Native:   &native,
		Tokens: map[string]chainevm.Asset{
			testContract: {ChainAssetID: testTokenID, Decimals: 6},
		},
	}
}

func writeEnvelope(w http.ResponseWriter, result string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"status":"1","message":"OK","result":%s}`, result)
}

// lyingNormalRow is what an indexer says about a transaction. Every field but
// the hash is deliberately false, because every field but the hash is ignored.
func lyingNormalRow(hash string, block int64) string {
	return fmt.Sprintf(
		`{"blockNumber":"%d","timeStamp":"1700000000","hash":%q,"from":"0x9999999999999999999999999999999999999999","to":"0x8888888888888888888888888888888888888888","value":"999000000000000000000","gasPrice":"1000000000","isError":"0","txreceipt_status":"1","input":"0x"}`,
		block, hash)
}

func lyingTokenLog(hash string, block int64) string {
	return fmt.Sprintf(
		`{"address":%q,"topics":[%q,%q,%q],"data":%q,"blockNumber":"0x%x","blockHash":%q,"timeStamp":"0x6553f100","logIndex":"0x77","transactionHash":%q,"transactionIndex":"0x9"}`,
		testContract, chainevm.ERC20TransferTopic,
		addressTopic("0x9999999999999999999999999999999999999999"),
		addressTopic("0x8888888888888888888888888888888888888888"),
		uint256Word(999_999_999), block, "0x"+strings.Repeat("f", 64), hash)
}

func payloadBatch(t *testing.T, page historybackfill.Page) canonical.Batch {
	t.Helper()
	batch, ok := page.Payload.(canonical.Batch)
	if !ok {
		t.Fatalf("payload type = %T, want canonical.Batch", page.Payload)
	}
	return batch
}

func safeFailure(t *testing.T, err error) *historybackfill.SafeError {
	t.Helper()
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) {
		t.Fatalf("error %T %v is not SafeError", err, err)
	}
	return safe
}

func addressTopic(address string) string {
	return "0x" + strings.Repeat("0", 24) + strings.TrimPrefix(address, "0x")
}

func uint256Word(value uint64) string {
	return "0x" + fmt.Sprintf("%064x", value)
}

func findEffect(t *testing.T, batch canonical.Batch, kind models.ChainEffectKind, address string) canonical.Effect {
	t.Helper()
	for _, transaction := range batch.Transactions {
		for _, event := range transaction.Events {
			for _, effect := range event.Effects {
				if effect.Kind == kind && strings.EqualFold(effect.Address, address) {
					return effect
				}
			}
		}
	}
	t.Fatalf("no %s effect for %s in %+v", kind, address, batch.Transactions)
	return canonical.Effect{}
}

// TestIndexerClaimsAreDiscardedAndOnlyNodeValuesAreWritten is the adversarial
// case R1 names: the indexer reports one amount, asset, recipient and outcome,
// the node proves another, and only the node's answer may reach the ledger.
func TestIndexerClaimsAreDiscardedAndOnlyNodeValuesAreWritten(t *testing.T) {
	chain := newNodeChain(t)
	// The node's truth: 7 wei to the wallet at block 99, succeeded.
	hash := chain.include(includedTransaction{
		sender: chain.otherKey, block: 99, index: 3,
		recipient: chain.wallet, value: big.NewInt(7), succeeded: true,
	})

	adapter, _ := testAdapter(t, chain, StreamTxList, 1, nativeSnapshot(),
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("action") != "txlist" {
				t.Errorf("indexer proxy endpoint %q was called", r.URL.Query().Get("action"))
				http.Error(w, "unexpected", http.StatusBadRequest)
				return
			}
			if r.URL.Query().Get("page") == "1" {
				// The indexer claims 999 ETH between two strangers at block 91.
				writeEnvelope(w, "["+lyingNormalRow(hash, 91)+"]")
				return
			}
			writeEnvelope(w, "[]")
		})

	page, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTxList))
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	batch := payloadBatch(t, page)
	if len(batch.Transactions) != 1 {
		t.Fatalf("transactions = %+v", batch.Transactions)
	}
	transaction := batch.Transactions[0]
	if transaction.TxHash != hash || transaction.Block.Position != 99 ||
		transaction.Block.Hash != chain.blockHash(99) || transaction.TransactionIndex != 3 {
		t.Fatalf("indexer position was written instead of the node's: %+v", transaction.Block)
	}
	if transaction.SenderAddress == nil || !strings.EqualFold(*transaction.SenderAddress, chain.other.Hex()) {
		t.Fatalf("sender = %v, want the node's %s", transaction.SenderAddress, chain.other.Hex())
	}
	credit := findEffect(t, batch, models.ChainEffectKindBalanceDelta, chain.wallet.Hex())
	if credit.RawAmount != "7" {
		t.Fatalf("credited %q, want the node's 7 wei and not the indexer's 999 ETH", credit.RawAmount)
	}
	fee := findEffect(t, batch, models.ChainEffectKindFee, chain.other.Hex())
	if fee.RawAmount != "-21000000000000" {
		t.Fatalf("fee = %q, want the node receipt's gasUsed x effectiveGasPrice", fee.RawAmount)
	}
	if batch.Source != models.ChainEventSourceIndexer || !batch.ObservedAt.Equal(testNow) {
		t.Fatalf("batch provenance = %+v", batch)
	}
}

// TestIndexerSuccessClaimCannotResurrectARevertedTransaction pins the outcome
// half of the same rule. A reverted transaction moves no value; an indexer that
// says otherwise must not produce a credit.
func TestIndexerSuccessClaimCannotResurrectARevertedTransaction(t *testing.T) {
	chain := newNodeChain(t)
	hash := chain.include(includedTransaction{
		sender: chain.otherKey, block: 99, index: 0,
		recipient: chain.wallet, value: big.NewInt(5_000_000), succeeded: false,
	})
	adapter, _ := testAdapter(t, chain, StreamTxList, 10, nativeSnapshot(),
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("action") == "txlist" {
				writeEnvelope(w, "["+lyingNormalRow(hash, 99)+"]")
				return
			}
			http.Error(w, "unexpected", http.StatusBadRequest)
		})

	page, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTxList))
	if err != nil {
		t.Fatalf("reverted page: %v", err)
	}
	batch := payloadBatch(t, page)
	// The wallet is only a recipient of a reverted transfer, so nothing about
	// this transaction names it and it is not imported at all.
	if len(batch.Transactions) != 0 {
		t.Fatalf("a reverted transfer was credited: %+v", batch.Transactions)
	}
}

// TestTokenEffectsComeFromTheNodeReceiptLogs covers the ERC-20 half: the log
// the indexer describes is ignored, the receipt's own log is decoded.
func TestTokenEffectsComeFromTheNodeReceiptLogs(t *testing.T) {
	chain := newNodeChain(t)
	contract := common.HexToAddress(testContract)
	hash := chain.include(includedTransaction{
		sender: chain.otherKey, block: 99, index: 2, recipient: contract,
		value: big.NewInt(0), succeeded: true,
		logs: transferLog(contract, chain.other, chain.wallet, big.NewInt(1_250_000), 5),
	})
	adapter, _ := testAdapter(t, chain, StreamTokenTx, 10, tokenSnapshot(),
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("action") != "getLogs" {
				t.Errorf("indexer action %q was called", r.URL.Query().Get("action"))
				http.Error(w, "unexpected", http.StatusBadRequest)
				return
			}
			writeEnvelope(w, "["+lyingTokenLog(hash, 99)+"]")
		})

	page, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTokenTx))
	if err != nil {
		t.Fatalf("token page: %v", err)
	}
	batch := payloadBatch(t, page)
	if len(batch.Transactions) != 1 {
		t.Fatalf("token transactions = %+v", batch.Transactions)
	}
	var tokenEvent canonical.Event
	for _, event := range batch.Transactions[0].Events {
		if event.EventKind == chainevm.EventKindERC20Transfer {
			tokenEvent = event
		}
	}
	wantKey := "evm:" + hash + ":erc20:" + strings.ToLower(testContract) + ":5"
	if tokenEvent.EventKey != wantKey {
		t.Fatalf("token event key %q, want the node log index in %q", tokenEvent.EventKey, wantKey)
	}
	credit := findEffect(t, batch, models.ChainEffectKindBalanceDelta, chain.wallet.Hex())
	if credit.RawAmount != "1250000" || credit.ChainAssetID != testTokenID {
		t.Fatalf("token credit = %+v, want the node receipt's 1250000", credit)
	}
}

// TestIndexerInventedTokenTransferIsNotWritten is the same rule with nothing to
// fall back on: the indexer names a transfer the receipt does not contain, so
// no ERC-20 event exists to write and the wallet is credited nothing.
func TestIndexerInventedTokenTransferIsNotWritten(t *testing.T) {
	chain := newNodeChain(t)
	hash := chain.include(includedTransaction{
		sender: chain.otherKey, block: 99, index: 0,
		recipient: chain.other, value: big.NewInt(1), succeeded: true,
	})
	adapter, _ := testAdapter(t, chain, StreamTokenTx, 10, tokenSnapshot(),
		func(w http.ResponseWriter, r *http.Request) {
			writeEnvelope(w, "["+lyingTokenLog(hash, 99)+"]")
		})

	page, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTokenTx))
	if err != nil {
		t.Fatalf("invented token page: %v", err)
	}
	if batch := payloadBatch(t, page); len(batch.Transactions) != 0 {
		t.Fatalf("an invented token transfer was imported: %+v", batch.Transactions)
	}
}

// TestMissingCanonicalEvidenceWritesNothingAndDoesNotAdvance covers the third
// R1 clause: absent node evidence fails visibly with zero effects, zero
// postings and no cursor movement.
func TestMissingCanonicalEvidenceWritesNothingAndDoesNotAdvance(t *testing.T) {
	tests := []struct {
		name      string
		break_    func(*nodeChain, common.Hash)
		retryable bool
	}{
		// Absent evidence is retryable on purpose: a pruned or lagging replica
		// and a lying indexer are indistinguishable from here, and a bounded
		// retry budget ends in the truthful terminal state either way.
		{
			name: "node has never seen the transaction",
			break_: func(chain *nodeChain, hash common.Hash) {
				delete(chain.rpc.transactions, hash)
			},
			retryable: true,
		},
		{
			name: "node call fails",
			break_: func(chain *nodeChain, hash common.Hash) {
				chain.rpc.failures[hash] = &net.DNSError{Err: "connection reset", IsTemporary: true}
			},
			retryable: true,
		},
		{
			name: "receipt is missing",
			break_: func(chain *nodeChain, hash common.Hash) {
				delete(chain.rpc.receipts, hash)
			},
			retryable: true,
		},
		// A receipt in a block that is not canonical at its height is what the
		// node answers mid-reorg, when the receipt and the header were read
		// either side of the switch. Retried against the attempt budget it
		// self-heals, and if it does not it ends in the same terminal state.
		{
			name: "receipt block is not canonical at that height",
			break_: func(chain *nodeChain, hash common.Hash) {
				orphaned := *chain.rpc.receipts[hash]
				orphaned.BlockHash = common.HexToHash("0xdead")
				chain.rpc.receipts[hash] = &orphaned
			},
			retryable: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			chain := newNodeChain(t)
			hash := chain.include(includedTransaction{
				sender: chain.otherKey, block: 99, index: 0,
				recipient: chain.wallet, value: big.NewInt(9), succeeded: true,
			})
			test.break_(chain, common.HexToHash(hash))

			adapter, _ := testAdapter(t, chain, StreamTxList, 10, nativeSnapshot(),
				func(w http.ResponseWriter, _ *http.Request) {
					writeEnvelope(w, "["+lyingNormalRow(hash, 99)+"]")
				})
			job := testJob(t, chain, StreamTxList)
			page, err := adapter.FetchPage(context.Background(), job)
			if err == nil {
				t.Fatalf("missing canonical evidence produced page %+v", page)
			}
			if page.Payload != nil || page.OpaqueCursor != nil || page.Done {
				t.Fatalf("failed page carried state: %+v", page)
			}
			if safe := safeFailure(t, err); safe.Retryable != test.retryable {
				t.Fatalf("retryable = %v, want %v (%v)", safe.Retryable, test.retryable, err)
			}
		})
	}
}

// TestFrozenBoundaryIsEnforcedOnNodeEvidence proves the handoff point is
// decided by the node. The indexer places the transaction safely below H; the
// node places it above, which belongs to the live scanner.
func TestFrozenBoundaryIsEnforcedOnNodeEvidence(t *testing.T) {
	chain := newNodeChain(t)
	hash := chain.include(includedTransaction{
		sender: chain.otherKey, block: 101, index: 0,
		recipient: chain.wallet, value: big.NewInt(9), succeeded: true,
	})
	adapter, _ := testAdapter(t, chain, StreamTxList, 10, nativeSnapshot(),
		func(w http.ResponseWriter, _ *http.Request) {
			writeEnvelope(w, "["+lyingNormalRow(hash, 99)+"]")
		})
	_, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTxList))
	if err == nil {
		t.Fatal("a transaction above the frozen boundary was imported")
	}
	if safe := safeFailure(t, err); safe.Retryable {
		t.Fatalf("boundary violation = %+v", safe)
	}
}

func TestTxListUsesFrozenBoundaryAndCommitsEmptyTerminalPage(t *testing.T) {
	chain := newNodeChain(t)
	hash := chain.include(includedTransaction{
		sender: chain.walletKey, block: 99, index: 0,
		recipient: chain.other, value: big.NewInt(1_000), succeeded: true,
	})
	var listCalls atomic.Int64
	adapter, _ := testAdapter(t, chain, StreamTxList, 1, nativeSnapshot(),
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("action") != "txlist" {
				http.Error(w, "unexpected", http.StatusBadRequest)
				return
			}
			listCalls.Add(1)
			if got := r.URL.Query().Get("endblock"); got != "100" {
				t.Errorf("endblock = %q, want frozen H=100", got)
			}
			if got := r.URL.Query().Get("chainid"); got != "1" {
				t.Errorf("chainid = %q", got)
			}
			if r.URL.Query().Get("page") == "1" {
				writeEnvelope(w, "["+lyingNormalRow(hash, 99)+"]")
				return
			}
			writeEnvelope(w, "[]")
		})

	job := testJob(t, chain, StreamTxList)
	first, err := adapter.FetchPage(context.Background(), job)
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.Done {
		t.Fatal("full provider page must continue")
	}
	batch := payloadBatch(t, first)
	if batch.Status != models.ChainEventStatusObserved || batch.Finality != models.ChainFinalityProvisional {
		t.Fatalf("indexer asserted status/finality %q/%q", batch.Status, batch.Finality)
	}
	if len(batch.Transactions) != 1 || len(batch.Transactions[0].Events) != 2 {
		t.Fatalf("transactions/events = %+v", batch.Transactions)
	}
	var state cursor
	if err := json.Unmarshal(first.OpaqueCursor, &state); err != nil {
		t.Fatal(err)
	}
	if state.Page != 2 || state.Complete {
		t.Fatalf("first cursor = %+v", state)
	}

	job.OpaqueCursor = first.OpaqueCursor
	second, err := adapter.FetchPage(context.Background(), job)
	if err != nil {
		t.Fatalf("terminal page: %v", err)
	}
	if !second.Done || len(payloadBatch(t, second).Transactions) != 0 {
		t.Fatalf("empty terminal page = %+v", second)
	}
	if listCalls.Load() != 2 {
		t.Fatalf("list calls = %d, want 2", listCalls.Load())
	}
}

func TestShortPageCannotAdvanceWithoutVerifiedCoverage(t *testing.T) {
	chain := newNodeChain(t)
	hash := chain.include(includedTransaction{
		sender: chain.walletKey, block: 99, index: 0,
		recipient: chain.other, value: big.NewInt(1), succeeded: true,
	})
	tests := []struct {
		name string
		rows string
	}{
		{name: "empty terminal page", rows: "[]"},
		{name: "nonempty terminal page", rows: "[" + lyingNormalRow(hash, 99) + "]"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var pages []string
			adapter, _ := testAdapterWithVerifier(
				t, chain, StreamTxList, 10, nativeSnapshot(), nil,
				func(w http.ResponseWriter, r *http.Request) {
					pages = append(pages, r.URL.Query().Get("page"))
					writeEnvelope(w, test.rows)
				},
			)
			job := testJob(t, chain, StreamTxList)
			for attempt := 0; attempt < 2; attempt++ {
				page, err := adapter.FetchPage(context.Background(), job)
				if err == nil {
					t.Fatalf("attempt %d returned terminal page %+v", attempt+1, page)
				}
				safe := safeFailure(t, err)
				if !safe.Retryable || safe.Code != "history_evm_terminal_verifier_unconfigured" {
					t.Fatalf("attempt %d failure = %+v", attempt+1, safe)
				}
			}
			if !reflect.DeepEqual(pages, []string{"1", "1"}) {
				t.Fatalf("provider cursor advanced across failed proof: pages=%v", pages)
			}
		})
	}
}

func TestFullPageDoesNotRequireTerminalCoverageEvidence(t *testing.T) {
	chain := newNodeChain(t)
	hash := chain.include(includedTransaction{
		sender: chain.walletKey, block: 99, index: 0,
		recipient: chain.other, value: big.NewInt(1), succeeded: true,
	})
	adapter, _ := testAdapterWithVerifier(
		t, chain, StreamTxList, 1, nativeSnapshot(), nil,
		func(w http.ResponseWriter, _ *http.Request) {
			writeEnvelope(w, "["+lyingNormalRow(hash, 99)+"]")
		},
	)
	page, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTxList))
	if err != nil {
		t.Fatalf("full page: %v", err)
	}
	if page.Done {
		t.Fatal("full page completed without exhausting provider pagination")
	}
	var state cursor
	if err := json.Unmarshal(page.OpaqueCursor, &state); err != nil || state.Page != 2 {
		t.Fatalf("full-page cursor = %+v, %v", state, err)
	}
}

func TestTerminalCoverageEvidenceIsBoundToFrozenJob(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*TerminalEvidence)
		err    error
	}{
		{name: "provider below H", mutate: func(e *TerminalEvidence) { e.IndexedThrough = 99 }},
		{name: "boundary hash mismatch", mutate: func(e *TerminalEvidence) {
			e.BoundaryHash = "0x" + strings.Repeat("b", 64)
		}},
		{name: "provider mismatch", mutate: func(e *TerminalEvidence) { e.Provider = "other" }},
		{name: "chain mismatch", mutate: func(e *TerminalEvidence) { e.ChainID = 56 }},
		{name: "verifier mismatch", mutate: func(e *TerminalEvidence) { e.Verifier = "other" }},
		{name: "provider cannot verify", err: etherscan.ErrUnsupportedChain},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			chain := newNodeChain(t)
			verifier := &terminalVerifierStub{
				name: "test_indexed_through",
				verify: func(_ context.Context, request TerminalVerificationRequest) (TerminalEvidence, error) {
					if request.BlockchainID != testBlockchainID || request.ChainID != testChainID ||
						request.Provider != ProviderEtherscanV2 || request.Stream != StreamTxList ||
						request.FrozenPosition != 100 || request.FrozenBlockHash != chain.blockHash(100) ||
						request.AllowlistRevision != 7 {
						t.Errorf("terminal request = %+v", request)
					}
					if test.err != nil {
						return TerminalEvidence{}, test.err
					}
					evidence := TerminalEvidence{
						Verifier: "test_indexed_through", Provider: request.Provider,
						ChainID: request.ChainID, IndexedThrough: request.FrozenPosition,
						BoundaryHash: request.FrozenBlockHash,
					}
					test.mutate(&evidence)
					return evidence, nil
				},
			}
			adapter, _ := testAdapterWithVerifier(
				t, chain, StreamTxList, 10, nativeSnapshot(), verifier,
				func(w http.ResponseWriter, _ *http.Request) { writeEnvelope(w, "[]") },
			)
			page, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTxList))
			if err == nil {
				t.Fatalf("unverified provider completed page %+v", page)
			}
			safe := safeFailure(t, err)
			if !safe.Retryable || safe.Code != "history_evm_terminal_evidence_unavailable" {
				t.Fatalf("failure = %+v", safe)
			}
			if verifier.calls.Load() != 1 {
				t.Fatalf("verifier calls = %d", verifier.calls.Load())
			}
		})
	}
}

func TestLegacyCompleteCursorStillRequiresCoverageEvidence(t *testing.T) {
	chain := newNodeChain(t)
	var providerCalls atomic.Int64
	adapter, _ := testAdapterWithVerifier(
		t, chain, StreamTxList, 10, nativeSnapshot(), nil,
		func(http.ResponseWriter, *http.Request) { providerCalls.Add(1) },
	)
	job := testJob(t, chain, StreamTxList)
	job.OpaqueCursor = json.RawMessage(`{"version":1,"page":2,"complete":true}`)
	page, err := adapter.FetchPage(context.Background(), job)
	if err == nil || !safeFailure(t, err).Retryable {
		t.Fatalf("legacy complete cursor returned page=%+v err=%v", page, err)
	}
	if providerCalls.Load() != 0 {
		t.Fatalf("legacy complete cursor polled transaction provider %d times", providerCalls.Load())
	}
}

func TestProviderFailureClassificationIsRedactedAndDeterministic(t *testing.T) {
	tests := []struct {
		name      string
		handler   http.HandlerFunc
		retryable bool
	}{
		{
			name: "503 transient", retryable: true,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "private upstream body", http.StatusServiceUnavailable)
			},
		},
		// A malformed page is retried against the attempt budget, not written as
		// a permanent wallet failure: a maintenance page or a provider glitch
		// looks the same as a contract change, and only the budget tells them
		// apart without stranding a healthy wallet.
		{
			name: "malformed page retried", retryable: true,
			handler: func(w http.ResponseWriter, _ *http.Request) { writeEnvelope(w, `{}`) },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			chain := newNodeChain(t)
			adapter, _ := testAdapter(t, chain, StreamTxList, 10, nativeSnapshot(), test.handler)
			_, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTxList))
			if err == nil {
				t.Fatal("expected failure")
			}
			safe := safeFailure(t, err)
			if safe.Retryable != test.retryable {
				t.Fatalf("retryable = %v, want %v (%v)", safe.Retryable, test.retryable, err)
			}
			if strings.Contains(safe.PublicMessage, "private") || strings.Contains(safe.Code, "private") {
				t.Fatalf("public failure leaked provider body: %+v", safe)
			}
		})
	}
}

// TestInternalTransfersRequireATraceCapableNode covers the trace half of R1:
// the stream is unregistered without a canonical trace source, and with one it
// writes the node's traces rather than the indexer's trace rows.
func TestInternalTransfersRequireATraceCapableNode(t *testing.T) {
	chain := newNodeChain(t)
	client := etherscan.NewClient("http://unused.invalid", "", 0, nil)
	loader := &staticAssetLoader{snapshot: nativeSnapshot()}

	adapters, err := NewAdapters(testBlockchainID, testChainID, client, chain.source(), loader, Config{})
	if err != nil {
		t.Fatalf("new default adapters: %v", err)
	}
	var streams []string
	for _, adapter := range adapters {
		streams = append(streams, adapter.Key().Stream)
	}
	if !reflect.DeepEqual(streams, []string{StreamTxList, StreamTokenTx}) {
		t.Fatalf("default streams = %v, an indexer-only trace stream was registered", streams)
	}

	hash := chain.include(includedTransaction{
		sender: chain.otherKey, block: 99, index: 1,
		recipient: chain.other, value: big.NewInt(0), succeeded: true,
	})
	traces := &staticTraceSource{traces: map[string][]NativeTrace{
		hash: {{
			Path: "0_1", From: strings.ToLower(chain.other.Hex()),
			To: strings.ToLower(chain.wallet.Hex()), ValueAtomic: "1000", Succeeded: true,
		}},
	}}
	adapter, _ := testAdapterWith(
		t, chain, StreamTxListInternal, 10, nativeSnapshot(),
		acceptingTerminalVerifier(), traces,
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("action") != "txlistinternal" {
				http.Error(w, "unexpected", http.StatusBadRequest)
				return
			}
			// The indexer claims a 99-ETH trace to a stranger; only the path and
			// the parent hash survive, and even the path comes from the node.
			writeEnvelope(w, "["+lyingNormalRow(hash, 99)+"]")
		},
	)
	page, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTxListInternal))
	if err != nil {
		t.Fatalf("internal page: %v", err)
	}
	batch := payloadBatch(t, page)
	if len(batch.Transactions) != 1 || len(batch.Transactions[0].Events) != 1 {
		t.Fatalf("internal batch = %+v", batch.Transactions)
	}
	event := batch.Transactions[0].Events[0]
	wantKey := "evm:" + hash + ":native:trace:0_1"
	if event.EventKey != wantKey || event.ObservationKey != StreamTxListInternal+":"+wantKey {
		t.Fatalf("internal identity = %+v", event)
	}
	credit := findEffect(t, batch, models.ChainEffectKindBalanceDelta, chain.wallet.Hex())
	if credit.RawAmount != "1000" {
		t.Fatalf("trace credit = %q, want the trace source's 1000", credit.RawAmount)
	}
	if traces.calls.Load() != 1 {
		t.Fatalf("trace source calls = %d", traces.calls.Load())
	}
}

// TestATraceTheNodeDoesNotReportIsNotWritten is the negative half: an indexer
// trace row with no matching node trace credits nothing.
func TestATraceTheNodeDoesNotReportIsNotWritten(t *testing.T) {
	chain := newNodeChain(t)
	hash := chain.include(includedTransaction{
		sender: chain.otherKey, block: 99, index: 1,
		recipient: chain.other, value: big.NewInt(0), succeeded: true,
	})
	adapter, _ := testAdapterWith(
		t, chain, StreamTxListInternal, 10, nativeSnapshot(),
		acceptingTerminalVerifier(), &staticTraceSource{traces: map[string][]NativeTrace{}},
		func(w http.ResponseWriter, _ *http.Request) {
			writeEnvelope(w, "["+lyingNormalRow(hash, 99)+"]")
		},
	)
	page, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTxListInternal))
	if err != nil {
		t.Fatalf("internal page: %v", err)
	}
	if batch := payloadBatch(t, page); len(batch.Transactions) != 0 {
		t.Fatalf("an indexer-only trace was imported: %+v", batch.Transactions)
	}
}

func TestAdaptersRefuseToComposeWithoutACanonicalNode(t *testing.T) {
	chain := newNodeChain(t)
	client := etherscan.NewClient("http://unused.invalid", "", 0, nil)
	loader := &staticAssetLoader{snapshot: nativeSnapshot()}
	if _, err := NewAdapters(testBlockchainID, testChainID, client, nil, loader, Config{}); err == nil {
		t.Fatal("history adapters composed without a canonical node source")
	}
	if _, err := NewAdapters(testBlockchainID, testChainID, nil, chain.source(), loader, Config{}); err == nil {
		t.Fatal("history adapters composed without an indexer client")
	}
}

func TestImmutableAllowlistRevisionFailsBeforeProviderCall(t *testing.T) {
	chain := newNodeChain(t)
	var providerCalls atomic.Int64
	snapshot := tokenSnapshot()
	snapshot.Revision++
	adapter, loader := testAdapter(t, chain, StreamTokenTx, 10, snapshot,
		func(http.ResponseWriter, *http.Request) { providerCalls.Add(1) })
	_, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTokenTx))
	if err == nil || safeFailure(t, err).Retryable {
		t.Fatalf("revision mismatch error = %v", err)
	}
	if loader.calls.Load() != 1 || providerCalls.Load() != 0 {
		t.Fatalf("loader/provider calls = %d/%d", loader.calls.Load(), providerCalls.Load())
	}
}

func TestMalformedCursorIsPermanentAndDoesNotPollProvider(t *testing.T) {
	chain := newNodeChain(t)
	var calls atomic.Int64
	adapter, _ := testAdapter(t, chain, StreamTxList, 10, nativeSnapshot(),
		func(http.ResponseWriter, *http.Request) { calls.Add(1) })
	job := testJob(t, chain, StreamTxList)
	job.OpaqueCursor = json.RawMessage(`{"version":1,"page":1,"direction":"incoming"}`)
	_, err := adapter.FetchPage(context.Background(), job)
	if err == nil || safeFailure(t, err).Retryable {
		t.Fatalf("cursor error = %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("provider called for malformed cursor")
	}
}

func TestConfigUsesPostJuly2026EtherscanPageCap(t *testing.T) {
	_, err := Config{PageSize: 1001}.withDefaults()
	if err == nil {
		t.Fatal("page size above current Etherscan cap was accepted")
	}
	config, err := (Config{}).withDefaults()
	if err != nil || config.PageSize != defaultPageSize || strconv.Itoa(maximumPageSize) != "1000" {
		t.Fatalf("config defaults = %+v, %v", config, err)
	}
}

// TestAnUnprovableTerminalVerifierFailsPermanently.
//
// The adapter already treats a verifier that cannot ANSWER as retryable, which is
// right for a provider that is briefly unreachable. It is wrong for a verifier
// that can never answer: retrying asks the same provider the same unanswerable
// question forever, the job stays 'running', and an activation that never
// resolves never reaches an operator either. That is the silent-lane shape this
// codebase keeps being bitten by — a lane doing nothing looks exactly like a lane
// with nothing to do.
//
// 'failed' is both the truthful answer and the operable one: it is the status the
// resume command accepts, so an operator who configures a verifier with a real
// indexed-through contract can restart the job.
func TestAnUnprovableTerminalVerifierFailsPermanently(t *testing.T) {
	chain := newNodeChain(t)
	unprovable, err := NewUnprovableTerminalVerifier(
		"provider_boundary_block", "it proves block availability, not index completeness")
	if err != nil {
		t.Fatalf("build the unprovable verifier: %v", err)
	}
	adapter, _ := testAdapterWithVerifier(
		t, chain, StreamTxList, 10, nativeSnapshot(), unprovable,
		func(w http.ResponseWriter, _ *http.Request) { writeEnvelope(w, "[]") },
	)

	page, err := adapter.FetchPage(context.Background(), testJob(t, chain, StreamTxList))
	if err == nil {
		t.Fatalf("an unprovable verifier completed page %+v", page)
	}
	safe := safeFailure(t, err)
	if safe.Retryable {
		t.Fatalf("failure is retryable (%+v); the job would ask the same "+
			"unanswerable question forever and sit at 'running'", safe)
	}
	if safe.Code != "history_evm_terminal_coverage_unprovable" {
		t.Fatalf("failure code = %q, want history_evm_terminal_coverage_unprovable "+
			"— an operator who cannot tell this apart from a transient provider "+
			"outage will retry instead of configuring a verifier that can answer",
			safe.Code)
	}
}
