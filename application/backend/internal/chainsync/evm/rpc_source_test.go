package evm

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

type fakeRPC struct {
	blockNumber     uint64
	headers         map[string]*types.Header
	headerErrs      map[string]error
	blocks          map[uint64]*types.Block
	receipts        map[common.Hash]*types.Receipt
	receiptErrs     map[common.Hash]error
	transactions    map[common.Hash]*types.Transaction
	transactionErrs map[common.Hash]error
	pending         map[common.Hash]bool

	blockNumberCalls  atomic.Int32
	latestHeaderCalls atomic.Int32
	receiptCalls      atomic.Int32
}

func (f *fakeRPC) BlockNumber(context.Context) (uint64, error) {
	f.blockNumberCalls.Add(1)
	return f.blockNumber, nil
}

func (f *fakeRPC) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	key := strconv.FormatUint(f.blockNumber, 10)
	if number != nil {
		key = number.String()
	} else {
		// The latest header is the one at the node's head.
		f.latestHeaderCalls.Add(1)
	}
	if err := f.headerErrs[key]; err != nil {
		return nil, err
	}
	return f.headers[key], nil
}

func (f *fakeRPC) BlockByNumber(_ context.Context, number *big.Int) (*types.Block, error) {
	if number == nil || !number.IsUint64() {
		return nil, errors.New("invalid block request")
	}
	return f.blocks[number.Uint64()], nil
}

func (f *fakeRPC) TransactionReceipt(_ context.Context, hash common.Hash) (*types.Receipt, error) {
	f.receiptCalls.Add(1)
	if err := f.receiptErrs[hash]; err != nil {
		return nil, err
	}
	return f.receipts[hash], nil
}

func (f *fakeRPC) TransactionByHash(_ context.Context, hash common.Hash) (*types.Transaction, bool, error) {
	if err := f.transactionErrs[hash]; err != nil {
		return nil, false, err
	}
	transaction, known := f.transactions[hash]
	if !known {
		return nil, false, nil
	}
	return transaction, f.pending[hash], nil
}

// blockOnlyRPC is a node that can walk blocks but cannot answer by hash. It
// exists to prove the by-hash path refuses rather than degrades.
type blockOnlyRPC struct{ inner *fakeRPC }

func (r blockOnlyRPC) BlockNumber(ctx context.Context) (uint64, error) {
	return r.inner.BlockNumber(ctx)
}

func (r blockOnlyRPC) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	return r.inner.HeaderByNumber(ctx, number)
}

func (r blockOnlyRPC) BlockByNumber(ctx context.Context, number *big.Int) (*types.Block, error) {
	return r.inner.BlockByNumber(ctx, number)
}

func (r blockOnlyRPC) TransactionReceipt(ctx context.Context, hash common.Hash) (*types.Receipt, error) {
	return r.inner.TransactionReceipt(ctx, hash)
}

type rpcSourceFixture struct {
	chainID  *big.Int
	key      *ecdsa.PrivateKey
	from     common.Address
	to       common.Address
	contract common.Address
	header   *types.Header
	block    *types.Block
	tx       *types.Transaction
	receipt  *types.Receipt
	rpc      *fakeRPC
}

func newRPCSourceFixture(t *testing.T) rpcSourceFixture {
	t.Helper()
	chainID := big.NewInt(1337)
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	to := common.HexToAddress("0x2000000000000000000000000000000000000002")
	contract := common.HexToAddress("0x3000000000000000000000000000000000000003")
	tx, err := types.SignTx(types.NewTx(&types.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     7,
		GasTipCap: big.NewInt(2),
		GasFeeCap: big.NewInt(11),
		Gas:       90_000,
		To:        &to,
		Value:     big.NewInt(0),
		Data:      []byte{0xa9, 0x05, 0x9c, 0xbb},
	}), types.LatestSignerForChainID(chainID), key)
	if err != nil {
		t.Fatal(err)
	}
	header := &types.Header{
		ParentHash: common.HexToHash("0x1111"),
		Number:     big.NewInt(50),
		// Zero, not nil: the header round-trips through the node's JSON in
		// the raw-path tests, and nil marshals as the null go-ethereum refuses.
		// The hash is the same either way.
		Difficulty: new(big.Int),
		GasLimit:   30_000_000,
		Time:       1_720_000_000,
		BaseFee:    big.NewInt(9),
	}
	block := types.NewBlockWithHeader(header).WithBody(types.Body{Transactions: []*types.Transaction{tx}})
	from := crypto.PubkeyToAddress(key.PublicKey)
	receipt := &types.Receipt{
		Type:              tx.Type(),
		Status:            types.ReceiptStatusSuccessful,
		GasUsed:           41_000,
		EffectiveGasPrice: big.NewInt(10),
		TxHash:            tx.Hash(),
		BlockHash:         block.Hash(),
		BlockNumber:       new(big.Int).Set(block.Number()),
		TransactionIndex:  0,
		Logs: []*types.Log{{
			Address:     contract,
			Topics:      []common.Hash{common.HexToHash(ERC20TransferTopic), common.BytesToHash(from.Bytes()), common.BytesToHash(to.Bytes())},
			Data:        common.LeftPadBytes(big.NewInt(123456).Bytes(), 32),
			BlockNumber: block.NumberU64(),
			TxHash:      tx.Hash(),
			TxIndex:     0,
			BlockHash:   block.Hash(),
			Index:       9,
		}},
	}
	rpc := &fakeRPC{
		blockNumber: 50,
		headers: map[string]*types.Header{
			"50": header,
			"-4": {ParentHash: common.HexToHash("0x22"), Number: big.NewInt(49), GasLimit: 30_000_000, Time: header.Time - 1},
			"-3": {ParentHash: common.HexToHash("0x33"), Number: big.NewInt(48), GasLimit: 30_000_000, Time: header.Time - 2},
		},
		headerErrs:      make(map[string]error),
		blocks:          map[uint64]*types.Block{50: block},
		receipts:        map[common.Hash]*types.Receipt{tx.Hash(): receipt},
		receiptErrs:     make(map[common.Hash]error),
		transactions:    map[common.Hash]*types.Transaction{tx.Hash(): tx},
		transactionErrs: make(map[common.Hash]error),
		pending:         make(map[common.Hash]bool),
	}
	return rpcSourceFixture{
		chainID: chainID, key: key, from: from, to: to, contract: contract,
		header: header, block: block, tx: tx, receipt: receipt, rpc: rpc,
	}
}

func (f rpcSourceFixture) source(t *testing.T) *RPCSource {
	t.Helper()
	source, err := NewRPCSource(f.rpc, RPCSourceConfig{ChainID: f.chainID})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func TestRPCSourceBuildsStrictNodeOnlyDecoderObservations(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	envelope, err := fixture.source(t).Block(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	if envelope.Position != 50 || envelope.Hash != strings.ToLower(fixture.block.Hash().Hex()) ||
		envelope.ParentHash != strings.ToLower(fixture.block.ParentHash().Hex()) {
		t.Fatalf("unexpected block identity: %#v", envelope)
	}
	if !envelope.BlockTime.Equal(time.Unix(int64(fixture.header.Time), 0).UTC()) || len(envelope.Observations) != 1 {
		t.Fatalf("unexpected block payload: %#v", envelope)
	}
	observation := envelope.Observations[0]
	if observation.TxHash != strings.ToLower(fixture.tx.Hash().Hex()) || observation.BlockNumber != 50 ||
		observation.TransactionIndex != 0 || observation.From != strings.ToLower(fixture.from.Hex()) ||
		observation.FeeAtomic != "410000" || !observation.Succeeded || len(observation.Logs) != 1 {
		t.Fatalf("unexpected observation: %#v", observation)
	}
	if observation.Logs[0].LogIndex != 9 || observation.Logs[0].ContractAddress != strings.ToLower(fixture.contract.Hex()) {
		t.Fatalf("unexpected canonical log: %#v", observation.Logs[0])
	}

	decoder, err := NewDecoder(
		Asset{ChainAssetID: uuid.New(), Decimals: 18},
		map[string]Asset{fixture.contract.Hex(): {ChainAssetID: uuid.New(), Decimals: 6}},
	)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Events) != 2 || !strings.HasSuffix(decoded.Events[0].EventKey, ":erc20:"+strings.ToLower(fixture.contract.Hex())+":9") ||
		!strings.HasSuffix(decoded.Events[1].EventKey, ":fee") {
		t.Fatalf("unexpected decoded event keys: %#v", decoded.Events)
	}
}

func TestRPCSourceHeaderDoesNotReadBlockBodyOrReceipts(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	fixture.rpc.blocks[50] = nil
	fixture.rpc.receiptErrs[fixture.tx.Hash()] = errors.New("receipt path must not be called")

	header, err := fixture.source(t).Header(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	if header.Position != 50 || header.Hash != strings.ToLower(fixture.header.Hash().Hex()) ||
		header.ParentHash != strings.ToLower(fixture.header.ParentHash.Hex()) ||
		!header.BlockTime.Equal(time.Unix(int64(fixture.header.Time), 0).UTC()) {
		t.Fatalf("unexpected receipt-free header: %#v", header)
	}
}

func TestRPCSourceDoesNotSkipMissingOrMismatchedReceipts(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		fixture := newRPCSourceFixture(t)
		delete(fixture.rpc.receipts, fixture.tx.Hash())
		_, err := fixture.source(t).Block(context.Background(), 50)
		if err == nil || !strings.Contains(err.Error(), "missing receipt") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("wrong block", func(t *testing.T) {
		fixture := newRPCSourceFixture(t)
		fixture.receipt.BlockHash = common.HexToHash("0xbad")
		_, err := fixture.source(t).Block(context.Background(), 50)
		if err == nil || !strings.Contains(err.Error(), "inclusion block differs") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	// A failed receipt may carry logs (Polygon's bor emits LogFeeTransfer on
	// every transaction, reverted or not); they are not observations, and the
	// fee still is.
	t.Run("failed receipt logs are not carried", func(t *testing.T) {
		fixture := newRPCSourceFixture(t)
		fixture.receipt.Status = types.ReceiptStatusFailed
		envelope, err := fixture.source(t).Block(context.Background(), 50)
		if err != nil {
			t.Fatal(err)
		}
		observation := envelope.Observations[0]
		if observation.Succeeded || len(observation.Logs) != 0 || observation.FeeAtomic != "410000" {
			t.Fatalf("reverted observation = %#v", observation)
		}
	})
}

// The observed head is one read. It used to be two, eth_blockNumber and then
// the header at that number, which cost the scanner a second token wait on
// every head read and, behind a provider pool, could pair a number from one
// backend with a header from another. The latest header carries both.
func TestTheObservedHeadIsOneRead(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	heads, err := fixture.source(t).Heads(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if heads.Observed.Position != 50 {
		t.Fatalf("observed position = %d, want 50", heads.Observed.Position)
	}
	if calls := fixture.rpc.blockNumberCalls.Load(); calls != 0 {
		t.Fatalf("eth_blockNumber was called %d times; the latest header already names the position", calls)
	}
	if calls := fixture.rpc.latestHeaderCalls.Load(); calls != 1 {
		t.Fatalf("the latest header was read %d times, want once", calls)
	}
}

func TestRPCSourceHeadsValidateOptionalAndRequiredTags(t *testing.T) {
	fixed := time.Date(2026, 7, 13, 9, 0, 0, 0, time.UTC)
	fixture := newRPCSourceFixture(t)
	source, err := NewRPCSource(fixture.rpc, RPCSourceConfig{
		ChainID: fixture.chainID,
		Clock:   func() time.Time { return fixed },
	})
	if err != nil {
		t.Fatal(err)
	}
	heads, err := source.Heads(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if heads.Observed.Position != 50 || heads.Safe == nil || heads.Safe.Position != 49 ||
		heads.Finalized == nil || heads.Finalized.Position != 48 || !heads.ObservedAt.Equal(fixed) {
		t.Fatalf("unexpected heads: %#v", heads)
	}

	fixture.rpc.headerErrs["-4"] = errors.New("unsupported tag")
	optional, err := fixture.source(t).Heads(context.Background())
	if err != nil || optional.Safe != nil {
		t.Fatalf("optional safe tag did not degrade safely: heads=%#v err=%v", optional, err)
	}
	required, err := NewRPCSource(fixture.rpc, RPCSourceConfig{ChainID: fixture.chainID, RequireSafeTag: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := required.Heads(context.Background()); err == nil || !strings.Contains(err.Error(), "safe EVM head") {
		t.Fatalf("required tag error = %v", err)
	}
}

func TestRPCSourceRejectsProtectedTransactionFromAnotherChain(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	otherChain := big.NewInt(1)
	tx, err := types.SignTx(types.NewTx(&types.LegacyTx{
		Nonce: 1, GasPrice: big.NewInt(1), Gas: 21_000, To: &fixture.to, Value: big.NewInt(1),
	}), types.LatestSignerForChainID(otherChain), fixture.key)
	if err != nil {
		t.Fatal(err)
	}
	fixture.block = types.NewBlockWithHeader(fixture.header).WithBody(types.Body{Transactions: []*types.Transaction{tx}})
	fixture.rpc.blocks[50] = fixture.block
	fixture.rpc.receipts[tx.Hash()] = &types.Receipt{
		Status: types.ReceiptStatusSuccessful, GasUsed: 21_000, EffectiveGasPrice: big.NewInt(1),
		TxHash: tx.Hash(), BlockHash: fixture.block.Hash(), BlockNumber: big.NewInt(50),
	}
	_, err = fixture.source(t).Block(context.Background(), 50)
	if err == nil || !strings.Contains(err.Error(), "differs from configured") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestCompleteFeeAtomicIncludesBlobFee(t *testing.T) {
	transaction := types.NewTx(&types.LegacyTx{GasPrice: big.NewInt(7)})
	receipt := &types.Receipt{
		GasUsed: 3, EffectiveGasPrice: big.NewInt(11), BlobGasUsed: 5, BlobGasPrice: big.NewInt(13),
	}
	fee, err := completeFeeAtomic(transaction.GasPrice(), receipt)
	if err != nil {
		t.Fatal(err)
	}
	if fee.String() != "98" {
		t.Fatalf("fee = %s, want 98", fee)
	}
}

// TestTransactionByHashEqualsTheBlockWalkObservation is the convergence proof
// the historical importer depends on.
//
// History reads one transaction by hash; the live scanner reads the same
// transaction while walking its block. If those two paths could produce
// different observations, the same transfer would land twice with two amounts
// and only a reconciliation would notice. They are the same struct here, field
// for field, because both go through one builder.
func TestTransactionByHashEqualsTheBlockWalkObservation(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	source := fixture.source(t)

	envelope, err := source.Block(context.Background(), 50)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := source.TransactionByHash(context.Background(), strings.ToLower(fixture.tx.Hash().Hex()))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(envelope.Observations[0], evidence.Observation) {
		t.Fatalf("by-hash observation differs from the block walk:\n by hash: %#v\n by block: %#v",
			evidence.Observation, envelope.Observations[0])
	}
	if !evidence.BlockTime.Equal(envelope.BlockTime) {
		t.Fatalf("by-hash block time %s differs from block walk %s", evidence.BlockTime, envelope.BlockTime)
	}
	if evidence.Observation.ValueAtomic != fixture.tx.Value().String() {
		t.Fatalf("native value %q is not the node's %q", evidence.Observation.ValueAtomic, fixture.tx.Value())
	}
}

func TestTransactionByHashRefusesEvidenceItCannotProve(t *testing.T) {
	tests := []struct {
		name    string
		arrange func(*testing.T, rpcSourceFixture)
		want    string
	}{
		{
			name: "node has no such transaction",
			arrange: func(_ *testing.T, f rpcSourceFixture) {
				delete(f.rpc.transactions, f.tx.Hash())
			},
			want: "node has no such transaction",
		},
		{
			name: "transaction is still pending",
			arrange: func(_ *testing.T, f rpcSourceFixture) {
				f.rpc.pending[f.tx.Hash()] = true
			},
			want: "still pending",
		},
		{
			name: "node has no receipt",
			arrange: func(_ *testing.T, f rpcSourceFixture) {
				delete(f.rpc.receipts, f.tx.Hash())
			},
			want: "node has no receipt",
		},
		{
			name: "receipt block is not canonical at that height",
			arrange: func(_ *testing.T, f rpcSourceFixture) {
				orphan := *f.receipt
				orphan.BlockHash = common.HexToHash("0xdead")
				f.rpc.receipts[f.tx.Hash()] = &orphan
			},
			want: "not canonical at height",
		},
		{
			name: "receipt names another transaction",
			arrange: func(_ *testing.T, f rpcSourceFixture) {
				wrong := *f.receipt
				wrong.TxHash = common.HexToHash("0xbeef")
				f.rpc.receipts[f.tx.Hash()] = &wrong
			},
			want: "receipt transaction hash differs",
		},
		{
			name: "node call fails",
			arrange: func(_ *testing.T, f rpcSourceFixture) {
				f.rpc.transactionErrs[f.tx.Hash()] = errors.New("node is unreachable")
			},
			want: "node is unreachable",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRPCSourceFixture(t)
			// The hash is read BEFORE the fixture is broken: each fixture signs
			// with a fresh key, so a hash borrowed from another one would make
			// every case fail for the same uninteresting reason.
			hash := strings.ToLower(fixture.tx.Hash().Hex())
			test.arrange(t, fixture)
			evidence, err := fixture.source(t).TransactionByHash(context.Background(), hash)
			if err == nil {
				t.Fatalf("refused nothing, returned %#v", evidence)
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error %q does not name %q", err, test.want)
			}
			if !reflect.DeepEqual(evidence, CanonicalTransactionEvidence{}) {
				t.Fatalf("refused evidence is not empty: %#v", evidence)
			}
		})
	}
}

// TestTransactionByHashRefusesANodeThatCannotAnswerIt keeps the capability
// honest: a node without eth_getTransactionByHash returns an error, never a
// zero-valued observation that would decode into no effects at all.
func TestTransactionByHashRefusesANodeThatCannotAnswerIt(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	source, err := NewRPCSource(blockOnlyRPC{inner: fixture.rpc}, RPCSourceConfig{ChainID: fixture.chainID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.TransactionByHash(
		context.Background(), strings.ToLower(fixture.tx.Hash().Hex()),
	); !errors.Is(err, ErrTransactionByHashUnsupported) {
		t.Fatalf("block-only node error = %v, want ErrTransactionByHashUnsupported", err)
	}
	// The same node still scans blocks, so this is a missing capability and not
	// a broken node.
	if _, err := source.Block(context.Background(), 50); err != nil {
		t.Fatalf("block walk on a block-only node: %v", err)
	}
}
