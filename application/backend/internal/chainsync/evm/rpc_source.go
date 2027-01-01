package evm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type RPC interface {
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
	BlockByNumber(context.Context, *big.Int) (*types.Block, error)
	TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error)
}

// For what go-ethereum's typed client cannot do: bor's 0x7f state-sync type, eth_getBlockReceipts,
// traces. Without it: typed blocks, one receipt per transaction, no internal transfers.
type RawRPC interface {
	CallContext(ctx context.Context, result any, method string, args ...any) error
}

// Optional; a node that refuses batches fails the whole request and heads are read one by one.
type BatchRPC interface {
	BatchCallContext(context.Context, []gethrpc.BatchElem) error
}

type TransactionRPC interface {
	TransactionByHash(context.Context, common.Hash) (*types.Transaction, bool, error)
}

// History must never fall back to an indexer's claims.
var ErrTransactionByHashUnsupported = errors.New("EVM node does not expose eth_getTransactionByHash")

type CanonicalTransactionEvidence struct {
	Observation Observation
	BlockTime   time.Time
}

// Safe to reuse: every block's parent hash is checked, so a stale head only ends a drain early.
const (
	DefaultHeadsMemoWindow = time.Second
	MaximumHeadsMemoWindow = time.Second
)

type RPCSourceConfig struct {
	ChainID *big.Int
	Clock   func() time.Time
	// Zero reads the node every time.
	HeadsMemoWindow time.Duration
	Logger          *slog.Logger
	// DetectOPStack's answer: a receipt without l1Fee is refused, never read as free.
	OPStack bool
	// A block with transactions is never committed without its traces; every composed network sets it.
	RequireTraces bool
	// The method the network's last block was read with, from its TraceMethodKey; "" detects one.
	TraceMethod string
	// The network's count policy, asked when it matters: the method changes only once the node confirms the last
	// block read. Asked, not kept, so a console change applies without a restart.
	Confirmations func(context.Context) (uint64, error)
	// What a transaction moved when its block was read before a reorg took it: for a block that comes back and no longer
	// traces.
	StoredTransfers func(ctx context.Context, blockHash, txHash string) ([]InternalTransfer, error)
	// Records that a block is read without some transactions' internal transfers; nil: only the log says so.
	RecordUntraced func(ctx context.Context, position uint64, block string, transactions []string) error
}

type RPCSource struct {
	rpc             RPC
	chainID         *big.Int
	clock           func() time.Time
	logger          *slog.Logger
	headsMemoWindow time.Duration
	opStack         bool
	requireTraces   bool
	confirmations   func(context.Context) (uint64, error)

	headsMu           sync.Mutex
	heads             scan.Heads
	headsAt           time.Time
	headsHeld         bool
	tagsAheadLoggedAt time.Time

	capabilityMu             sync.Mutex
	blockReceiptsUnsupported bool
	traceMode                traceMode

	traceBackoff    traceBackoff
	storedTransfers func(ctx context.Context, blockHash, txHash string) ([]InternalTransfer, error)
	recordUntraced  func(ctx context.Context, position uint64, block string, transactions []string) error
}

func NewRPCSource(rpc RPC, config RPCSourceConfig) (*RPCSource, error) {
	if rpc == nil {
		return nil, errors.New("EVM RPC is required")
	}
	if config.ChainID == nil || config.ChainID.Sign() <= 0 {
		return nil, errors.New("positive EVM chain ID is required")
	}
	if config.HeadsMemoWindow < 0 || config.HeadsMemoWindow > MaximumHeadsMemoWindow {
		return nil, fmt.Errorf("EVM heads memo window must be between 0 and %s", MaximumHeadsMemoWindow)
	}
	clock := config.Clock
	if clock == nil {
		clock = time.Now
	}
	logger := config.Logger
	if logger == nil {
		logger = applog.L()
	}
	return &RPCSource{
		rpc:             rpc,
		chainID:         new(big.Int).Set(config.ChainID),
		clock:           clock,
		logger:          logger,
		headsMemoWindow: config.HeadsMemoWindow,
		opStack:         config.OPStack,
		requireTraces:   config.RequireTraces,
		confirmations:   config.Confirmations,
		traceMode:       traceModeOf(config.TraceMethod),
		traceBackoff:    traceBackoff{unanswered: true},
		storedTransfers: config.StoredTransfers,
		recordUntraced:  config.RecordUntraced,
	}, nil
}

func (s *RPCSource) Heads(ctx context.Context) (scan.Heads, error) {
	s.headsMu.Lock()
	defer s.headsMu.Unlock()
	now := s.clock()
	if s.headsHeld && s.headsMemoWindow > 0 && !now.Before(s.headsAt) && now.Sub(s.headsAt) <= s.headsMemoWindow {
		return s.heads, nil
	}
	heads, err := s.readHeads(ctx, now)
	if err != nil {
		return scan.Heads{}, err
	}
	s.heads, s.headsAt, s.headsHeld = heads, now, true
	return heads, nil
}

type headHeaders struct {
	observed, safe, finalized          *types.Header
	observedErr, safeErr, finalizedErr error
}

func (s *RPCSource) readHeads(ctx context.Context, now time.Time) (scan.Heads, error) {
	// One latest-header read, not eth_blockNumber then a header: a provider pool can mix backends.
	answers, batched := s.readHeadHeadersBatched(ctx)
	if !batched {
		answers = s.readHeadHeadersOneByOne(ctx)
	}
	if answers.observedErr != nil {
		return scan.Heads{}, fmt.Errorf("read observed EVM head: %w", answers.observedErr)
	}
	observedHeader := answers.observed
	if observedHeader == nil || observedHeader.Number == nil || !observedHeader.Number.IsUint64() {
		return scan.Heads{}, errors.New("read observed EVM head: invalid header")
	}
	position := observedHeader.Number.Uint64()
	observed, err := checkedHeaderHead("observed", position, observedHeader)
	if err != nil {
		return scan.Heads{}, err
	}

	heads := scan.Heads{Observed: observed, ObservedAt: now.UTC()}
	heads.Safe, err = taggedHead("safe", answers.safe, answers.safeErr)
	if err != nil {
		return scan.Heads{}, err
	}
	heads.Finalized, err = taggedHead("finalized", answers.finalized, answers.finalizedErr)
	if err != nil {
		return scan.Heads{}, err
	}
	s.dropTagsAhead(&heads, now)
	return heads, nil
}

// A pool answers each tag from its own backend: one above the latest block binds nothing (clamped, it would finalize a
// block no backend named final), and a safe tag below the finalized one gives way to it.
func (s *RPCSource) dropTagsAhead(heads *scan.Heads, now time.Time) {
	safe, finalized := heads.Safe, heads.Finalized
	if heads.Safe != nil && heads.Safe.Position > heads.Observed.Position {
		heads.Safe = nil
	}
	if heads.Finalized != nil && heads.Finalized.Position > heads.Observed.Position {
		heads.Finalized = nil
	}
	if heads.Safe != nil && heads.Finalized != nil && heads.Finalized.Position > heads.Safe.Position {
		heads.Safe = nil
	}
	if (heads.Safe == safe && heads.Finalized == finalized) ||
		(!s.tagsAheadLoggedAt.IsZero() && now.Sub(s.tagsAheadLoggedAt) < time.Minute) {
		return
	}
	s.tagsAheadLoggedAt = now
	s.logger.Warn("the node answered its latest, safe and finalized blocks out of order, as a load-balanced pool of "+
		"nodes does; this read leaves out a tag above the latest block, and a safe one below the finalized one",
		"chain_id", s.chainID.String(), "latest", heads.Observed.Position, "safe", tagPosition(safe),
		"finalized", tagPosition(finalized))
}

func tagPosition(head *scan.Head) any {
	if head == nil {
		return "none"
	}
	return head.Position
}

// false only when batching is unavailable or refused whole; a per-element error is an answer.
func (s *RPCSource) readHeadHeadersBatched(ctx context.Context) (headHeaders, bool) {
	batch, ok := s.rpc.(BatchRPC)
	if !ok {
		return headHeaders{}, false
	}
	var answers headHeaders
	elems := []gethrpc.BatchElem{
		{Method: "eth_getBlockByNumber", Args: []any{"latest", false}, Result: &answers.observed},
		{Method: "eth_getBlockByNumber", Args: []any{"safe", false}, Result: &answers.safe},
		{Method: "eth_getBlockByNumber", Args: []any{"finalized", false}, Result: &answers.finalized},
	}
	if err := batch.BatchCallContext(ctx, elems); err != nil {
		return headHeaders{}, false
	}
	answers.observedErr, answers.safeErr, answers.finalizedErr = elems[0].Error, elems[1].Error, elems[2].Error
	return answers, true
}

func (s *RPCSource) readHeadHeadersOneByOne(ctx context.Context) headHeaders {
	var answers headHeaders
	answers.observed, answers.observedErr = s.rpc.HeaderByNumber(ctx, nil)
	if answers.observedErr != nil {
		return answers
	}
	answers.safe, answers.safeErr = s.rpc.HeaderByNumber(ctx, big.NewInt(int64(gethrpc.SafeBlockNumber)))
	answers.finalized, answers.finalizedErr = s.rpc.HeaderByNumber(ctx, big.NewInt(int64(gethrpc.FinalizedBlockNumber)))
	return answers
}

// An error or empty answer means absent.
func taggedHead(name string, header *types.Header, err error) (*scan.Head, error) {
	if err != nil || header == nil {
		return nil, nil
	}
	if header.Number == nil || !header.Number.IsUint64() {
		return nil, fmt.Errorf("read %s EVM head: invalid position", name)
	}
	head, err := checkedHeaderHead(name, header.Number.Uint64(), header)
	if err != nil {
		return nil, err
	}
	return &head, nil
}

func checkedHeaderHead(name string, expected uint64, header *types.Header) (scan.Head, error) {
	if header == nil || header.Number == nil || !header.Number.IsUint64() {
		return scan.Head{}, fmt.Errorf("read %s EVM head: invalid header", name)
	}
	if header.Number.Uint64() != expected {
		return scan.Head{}, fmt.Errorf("read %s EVM head: position %d differs from requested %d", name, header.Number.Uint64(), expected)
	}
	hash := header.Hash()
	if hash == (common.Hash{}) {
		return scan.Head{}, fmt.Errorf("read %s EVM head: zero block hash", name)
	}
	return scan.Head{Position: expected, Hash: canonicalHash(hash)}, nil
}

func (s *RPCSource) Header(ctx context.Context, position uint64) (scan.BlockHeader, error) {
	if position > math.MaxInt64 {
		return scan.BlockHeader{}, errors.New("EVM block position exceeds persistence range")
	}
	header, err := s.rpc.HeaderByNumber(ctx, new(big.Int).SetUint64(position))
	if err != nil {
		return scan.BlockHeader{}, fmt.Errorf("read EVM block header %d: %w", position, err)
	}
	head, err := checkedHeaderHead("block", position, header)
	if err != nil {
		return scan.BlockHeader{}, fmt.Errorf("read EVM block header %d: %w", position, err)
	}
	if position > 0 && header.ParentHash == (common.Hash{}) {
		return scan.BlockHeader{}, fmt.Errorf("read EVM block header %d: zero parent hash", position)
	}
	if header.Time > math.MaxInt64 {
		return scan.BlockHeader{}, fmt.Errorf("read EVM block header %d: timestamp exceeds persistence range", position)
	}
	return scan.BlockHeader{
		Position: position, Hash: head.Hash,
		ParentHash: canonicalHash(header.ParentHash),
		BlockTime:  time.Unix(int64(header.Time), 0).UTC(),
	}, nil
}

func (s *RPCSource) Block(ctx context.Context, position uint64) (scan.BlockEnvelope[Observation], error) {
	if position > math.MaxInt64 {
		return scan.BlockEnvelope[Observation]{}, errors.New("EVM block position exceeds persistence range")
	}
	block, err := s.readBlock(ctx, position)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, fmt.Errorf("read EVM block %d: %w", position, namedHistoryError(err))
	}
	receipts, rollup, err := s.blockReceipts(ctx, block)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, fmt.Errorf("read EVM block %d receipts: %w", position, namedHistoryError(err))
	}
	transfers, traced, err := s.blockInternalTransfers(ctx, position, block, receipts)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, fmt.Errorf("read EVM block %d traces: %w", position, err)
	}
	return s.envelope(position, block, receipts, rollup, transfers, traced)
}

func (s *RPCSource) envelope(
	position uint64, block blockRead, receipts []*types.Receipt, rollup []rollupReceiptFields,
	transfers [][]InternalTransfer, traced traceMode,
) (scan.BlockEnvelope[Observation], error) {
	envelope := scan.BlockEnvelope[Observation]{
		Position:     position,
		Hash:         canonicalHash(block.hash),
		ParentHash:   canonicalHash(block.parentHash),
		BlockTime:    time.Unix(int64(block.time), 0).UTC(), //nolint:gosec // G115: readBlock refused one past MaxInt64
		Metadata:     traced.metadata(),
		Observations: make([]Observation, 0, len(block.transactions)),
	}
	for index, transaction := range block.transactions {
		var internal []InternalTransfer
		if transfers != nil {
			internal = transfers[index]
		}
		observation, observationErr := s.observation(
			block.hash, position, uint64(index), transaction, receipts[index], rollup[index], internal)
		if observationErr != nil {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf("EVM block %d transaction %d: %w", position, index, observationErr)
		}
		envelope.Observations = append(envelope.Observations, observation)
	}
	return envelope, nil
}

type blockRead struct {
	hash         common.Hash
	parentHash   common.Hash
	time         uint64
	gasLimit     uint64
	transactions []nodeTransaction
}

func (s *RPCSource) readBlock(ctx context.Context, position uint64) (blockRead, error) {
	if raw, ok := s.rpc.(RawRPC); ok {
		return s.readRawBlock(ctx, raw, position)
	}
	block, err := s.rpc.BlockByNumber(ctx, new(big.Int).SetUint64(position))
	if err != nil {
		return blockRead{}, err
	}
	if block == nil || block.Number() == nil || !block.Number().IsUint64() {
		return blockRead{}, errors.New("invalid response")
	}
	if block.NumberU64() != position {
		return blockRead{}, fmt.Errorf("node returned position %d", block.NumberU64())
	}
	if block.Hash() == (common.Hash{}) {
		return blockRead{}, errors.New("zero hash")
	}
	if position > 0 && block.ParentHash() == (common.Hash{}) {
		return blockRead{}, errors.New("zero parent hash")
	}
	if block.Time() > math.MaxInt64 {
		return blockRead{}, errors.New("timestamp exceeds persistence range")
	}
	read := blockRead{
		hash: block.Hash(), parentHash: block.ParentHash(), time: block.Time(), gasLimit: block.GasLimit(),
		transactions: make([]nodeTransaction, 0, len(block.Transactions())),
	}
	for index, transaction := range block.Transactions() {
		converted, convertErr := s.typedTransaction(transaction)
		if convertErr != nil {
			return blockRead{}, fmt.Errorf("transaction %d: %w", index, convertErr)
		}
		read.transactions = append(read.transactions, converted)
	}
	return read, nil
}

// Check the chain ID before sender recovery, or a foreign-chain signature reads as unrecoverable.
func (s *RPCSource) typedTransaction(transaction *types.Transaction) (nodeTransaction, error) {
	if transaction == nil {
		return nodeTransaction{}, errors.New("nil transaction")
	}
	var chainID *big.Int
	if transaction.Protected() {
		chainID = transaction.ChainId()
		if chainID.Cmp(s.chainID) != 0 {
			return nodeTransaction{}, fmt.Errorf("transaction chain ID %s differs from configured %s", chainID, s.chainID)
		}
	}
	sender, err := types.Sender(types.LatestSignerForChainID(s.chainID), transaction)
	if err != nil {
		return nodeTransaction{}, fmt.Errorf("recover sender: %w", err)
	}
	return nodeTransaction{
		Hash: transaction.Hash(), From: sender, To: transaction.To(), Nonce: new(transaction.Nonce()),
		Value: transaction.Value(), Input: transaction.Data(), GasPrice: transaction.GasPrice(), ChainID: chainID,
	}, nil
}

// The header read proves the receipt's block is canonical, not an orphan still served by hash.
func (s *RPCSource) TransactionByHash(ctx context.Context, hash string) (CanonicalTransactionEvidence, error) {
	byHash, supported := s.rpc.(TransactionRPC)
	if !supported {
		return CanonicalTransactionEvidence{}, ErrTransactionByHashUnsupported
	}
	raw, err := decodeFixedHex(hash, 32)
	if err != nil {
		return CanonicalTransactionEvidence{}, fmt.Errorf("canonical transaction hash: %w", err)
	}
	requested := common.BytesToHash(raw)

	transaction, pending, err := byHash.TransactionByHash(ctx, requested)
	if err != nil {
		return CanonicalTransactionEvidence{}, fmt.Errorf("read EVM transaction %s: %w", hash, err)
	}
	if transaction == nil {
		return CanonicalTransactionEvidence{}, fmt.Errorf("read EVM transaction %s: node has no such transaction", hash)
	}
	if pending {
		return CanonicalTransactionEvidence{}, fmt.Errorf("read EVM transaction %s: transaction is still pending", hash)
	}
	if transaction.Hash() != requested {
		return CanonicalTransactionEvidence{}, fmt.Errorf("read EVM transaction %s: node returned transaction %s", hash, transaction.Hash().Hex())
	}

	receipt, rollup, err := s.transactionReceipt(ctx, requested)
	if err != nil {
		return CanonicalTransactionEvidence{}, fmt.Errorf("read EVM receipt %s: %w", hash, err)
	}
	if receipt == nil {
		return CanonicalTransactionEvidence{}, fmt.Errorf("read EVM receipt %s: node has no receipt", hash)
	}
	if receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() {
		return CanonicalTransactionEvidence{}, fmt.Errorf("read EVM receipt %s: invalid inclusion block number", hash)
	}
	if receipt.BlockHash == (common.Hash{}) {
		return CanonicalTransactionEvidence{}, fmt.Errorf("read EVM receipt %s: zero inclusion block hash", hash)
	}

	header, err := s.rpc.HeaderByNumber(ctx, new(big.Int).Set(receipt.BlockNumber))
	if err != nil {
		return CanonicalTransactionEvidence{}, fmt.Errorf("read EVM block header %d: %w", receipt.BlockNumber, err)
	}
	if header == nil || header.Number == nil || !header.Number.IsUint64() ||
		header.Number.Uint64() != receipt.BlockNumber.Uint64() {
		return CanonicalTransactionEvidence{}, fmt.Errorf("read EVM block header %d: invalid header", receipt.BlockNumber)
	}
	if header.Hash() != receipt.BlockHash {
		return CanonicalTransactionEvidence{}, fmt.Errorf(
			"EVM transaction %s is in block %s, which is not canonical at height %d",
			hash, receipt.BlockHash.Hex(), receipt.BlockNumber,
		)
	}
	if header.Time > math.MaxInt64 {
		return CanonicalTransactionEvidence{}, fmt.Errorf("read EVM block header %d: timestamp exceeds persistence range", receipt.BlockNumber)
	}

	converted, err := s.typedTransaction(transaction)
	if err != nil {
		return CanonicalTransactionEvidence{}, fmt.Errorf("EVM transaction %s: %w", hash, err)
	}
	observation, err := s.observation(
		receipt.BlockHash, receipt.BlockNumber.Uint64(), uint64(receipt.TransactionIndex), converted, receipt, rollup, nil,
	)
	if err != nil {
		return CanonicalTransactionEvidence{}, fmt.Errorf("EVM transaction %s: %w", hash, err)
	}
	return CanonicalTransactionEvidence{
		Observation: observation,
		BlockTime:   time.Unix(int64(header.Time), 0).UTC(),
	}, nil
}

// Not *types.Transaction: go-ethereum refuses unknown types (bor's 0x7f state-sync).
// On the raw path From is the node's answer: the zero address for a system transaction.
type nodeTransaction struct {
	Hash     common.Hash
	From     common.Address
	To       *common.Address
	Nonce    *uint64
	Value    *big.Int
	Input    []byte
	GasPrice *big.Int // fee fallback when a receipt omits effectiveGasPrice
	ChainID  *big.Int // what the signature commits to; nil for unprotected legacy and system transactions
}

func (s *RPCSource) observation(
	blockHash common.Hash,
	blockNumber uint64,
	index uint64,
	transaction nodeTransaction,
	receipt *types.Receipt,
	rollup rollupReceiptFields,
	internal []InternalTransfer,
) (Observation, error) {
	if transaction.ChainID != nil && transaction.ChainID.Cmp(s.chainID) != 0 {
		return Observation{}, fmt.Errorf("transaction chain ID %s differs from configured %s", transaction.ChainID, s.chainID)
	}
	if transaction.Value == nil || transaction.Value.Sign() < 0 {
		return Observation{}, errors.New("transaction has no valid value")
	}
	if receipt == nil {
		return Observation{}, errors.New("missing receipt")
	}
	if err := validateReceipt(blockHash, blockNumber, index, transaction.Hash, receipt); err != nil {
		return Observation{}, err
	}

	rollupFee, err := s.rollupFee(receipt, rollup)
	if err != nil {
		return Observation{}, err
	}
	fee, err := completeFeeAtomic(transaction.GasPrice, receipt, rollupFee)
	if err != nil {
		return Observation{}, err
	}
	var recipient *string
	if transaction.To != nil {
		value := canonicalAddress(*transaction.To)
		recipient = &value
	} else if receipt.Status == types.ReceiptStatusSuccessful && transaction.Value.Sign() > 0 {
		if receipt.ContractAddress == (common.Address{}) {
			return Observation{}, errors.New("successful value-bearing contract creation has no receipt contract address")
		}
		value := canonicalAddress(receipt.ContractAddress)
		recipient = &value
	}

	// Drop a reverted transaction's logs: bor emits LogFeeTransfer even on reverted transactions.
	var receiptLogs []*types.Log
	if receipt.Status == types.ReceiptStatusSuccessful {
		receiptLogs = receipt.Logs
	}
	logs := make([]LogObservation, 0, len(receiptLogs))
	for logPosition, entry := range receiptLogs {
		if entry == nil {
			return Observation{}, fmt.Errorf("receipt log %d is nil", logPosition)
		}
		if entry.TxHash != transaction.Hash || entry.BlockHash != blockHash || entry.BlockNumber != blockNumber || uint64(entry.TxIndex) != index {
			return Observation{}, fmt.Errorf("receipt log %d identity differs from parent transaction/block", logPosition)
		}
		if !entry.Removed && !erc20Transfer(entry) {
			continue
		}
		topics := make([]string, len(entry.Topics))
		for topicIndex, topic := range entry.Topics {
			topics[topicIndex] = canonicalHash(topic)
		}
		logs = append(logs, LogObservation{
			ContractAddress: canonicalAddress(entry.Address),
			Topics:          topics,
			Data:            hexutil.Encode(entry.Data),
			LogIndex:        uint64(entry.Index),
			Removed:         entry.Removed,
		})
	}

	return Observation{
		TxHash:            canonicalHash(transaction.Hash),
		BlockHash:         canonicalHash(blockHash),
		BlockNumber:       blockNumber,
		TransactionIndex:  index,
		From:              canonicalAddress(transaction.From),
		To:                recipient,
		Nonce:             transaction.Nonce,
		ValueAtomic:       transaction.Value.String(),
		FeeAtomic:         fee.String(),
		Input:             hexutil.Encode(transaction.Input),
		Succeeded:         receipt.Status == types.ReceiptStatusSuccessful,
		Logs:              logs,
		InternalTransfers: internal,
	}, nil
}

func validateReceipt(blockHash common.Hash, blockNumber uint64, index uint64, txHash common.Hash, receipt *types.Receipt) error {
	if receipt.Status != types.ReceiptStatusFailed && receipt.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("unsupported receipt status %d", receipt.Status)
	}
	if receipt.TxHash != txHash {
		return errors.New("receipt transaction hash differs from requested transaction")
	}
	if receipt.BlockHash != blockHash || receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() ||
		receipt.BlockNumber.Uint64() != blockNumber {
		return errors.New("receipt inclusion block differs from requested block")
	}
	if uint64(receipt.TransactionIndex) != index {
		return fmt.Errorf("receipt transaction index %d differs from block index %d", receipt.TransactionIndex, index)
	}
	return nil
}

// Everything the sender paid: gasUsed x price, the blob fee, and a rollup's L1 data and operator fees.
func completeFeeAtomic(gasPrice *big.Int, receipt *types.Receipt, rollupFee *big.Int) (*big.Int, error) {
	price := receipt.EffectiveGasPrice
	if price == nil {
		price = gasPrice
	}
	if price == nil || price.Sign() < 0 {
		return nil, errors.New("receipt has no valid effective gas price")
	}
	fee := new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasUsed), price)
	// Only a blob transaction buys blob gas: after Jovian an OP-stack receipt puts its DA footprint there.
	if receipt.Type == types.BlobTxType && receipt.BlobGasUsed > 0 {
		if receipt.BlobGasPrice == nil || receipt.BlobGasPrice.Sign() < 0 {
			return nil, errors.New("blob receipt has no valid blob gas price")
		}
		blobFee := new(big.Int).Mul(new(big.Int).SetUint64(receipt.BlobGasUsed), receipt.BlobGasPrice)
		fee.Add(fee, blobFee)
	}
	if rollupFee == nil || rollupFee.Sign() < 0 {
		return nil, errors.New("receipt has no valid rollup fee")
	}
	return fee.Add(fee, rollupFee), nil
}

func canonicalHash(value common.Hash) string {
	return value.Hex()
}

func canonicalAddress(value common.Address) string {
	return strings.ToLower(value.Hex())
}
