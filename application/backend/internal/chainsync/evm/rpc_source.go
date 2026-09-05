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

	"fiatless/internal/applog"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

// RPC is the node-only subset used by the canonical EVM scanner. Public
// indexers deliberately cannot implement this interface: they are bounded
// historical sources, never the live chain authority.
type RPC interface {
	BlockNumber(context.Context) (uint64, error)
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
	BlockByNumber(context.Context, *big.Int) (*types.Block, error)
	TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error)
}

// RawRPC is the untyped JSON-RPC call the production client exposes. The
// source uses it for everything go-ethereum's typed client cannot do: decode
// a block whose transaction types it does not know (bor's 0x7f state-sync
// transaction, Polygon block 93117280), read every receipt of a block in one
// eth_getBlockReceipts call, and trace a block for internal transfers.
//
// It is optional only so the typed-only node doubles elsewhere in the tree
// keep compiling. A node without it reads typed blocks and one receipt per
// transaction, and cannot see internal transfers.
type RawRPC interface {
	CallContext(ctx context.Context, result any, method string, args ...any) error
}

// TransactionRPC is the by-hash node capability the historical importer needs.
//
// It is deliberately NOT part of RPC. Live scanning walks whole blocks and has
// no use for it, and folding it into RPC would force every existing node
// implementation to grow a method for a caller it does not have.
type TransactionRPC interface {
	TransactionByHash(context.Context, common.Hash) (*types.Transaction, bool, error)
}

// ErrTransactionByHashUnsupported is returned when a node cannot answer
// eth_getTransactionByHash. History that cannot read the node has no canonical
// evidence and must not fall back to what an indexer claims.
var ErrTransactionByHashUnsupported = errors.New("EVM node does not expose eth_getTransactionByHash")

// CanonicalTransactionEvidence is one included transaction read only from the
// node. Observation is byte-identical to what the live scanner builds for the
// same transaction, which is what makes the historical and live imports of one
// transaction the same canonical events rather than two agreeing guesses.
type CanonicalTransactionEvidence struct {
	Observation Observation
	BlockTime   time.Time
}

// DefaultHeadsMemoWindow is the window the runtime should hand to
// RPCSourceConfig.HeadsMemoWindow. The scanner re-reads heads on every step
// of a drain (three to four RPCs each); within the window those steps share
// one read, so a drain of 25 steps costs one heads read per second at most.
//
// Reusing a head is safe because nothing is credited on a head's say-so. The
// scanner accepts a block only when its ParentHash names the last committed
// block, and when the block sits at the observed head it also requires the
// block hash to equal the head's hash, failing the step (a retry) otherwise.
// A stale head can therefore only make the scanner end a drain one block
// early or retry one cycle later; it can never make it commit a block the
// chain does not have. MaximumHeadsMemoWindow keeps that lag at one second.
const (
	DefaultHeadsMemoWindow = time.Second
	MaximumHeadsMemoWindow = time.Second
)

type RPCSourceConfig struct {
	ChainID             *big.Int
	RequireSafeTag      bool
	RequireFinalizedTag bool
	Clock               func() time.Time
	// HeadsMemoWindow is how long one Heads answer is reused; zero reads the
	// node every time. See DefaultHeadsMemoWindow.
	HeadsMemoWindow time.Duration
	// Logger receives the one-time capability notices (no eth_getBlockReceipts,
	// no trace method). Nil uses the process logger.
	Logger *slog.Logger
}

// RPCSource converts authoritative node blocks and receipts into the pure
// decoder's source-neutral observations. It never calls an explorer/indexer.
type RPCSource struct {
	rpc                 RPC
	chainID             *big.Int
	requireSafeTag      bool
	requireFinalizedTag bool
	clock               func() time.Time
	logger              *slog.Logger
	headsMemoWindow     time.Duration

	headsMu   sync.Mutex
	heads     Heads
	headsAt   time.Time
	headsHeld bool

	// Capabilities are probed by the first block read and remembered for the
	// life of the source: a node does not grow or lose eth_getBlockReceipts or
	// a trace method between two blocks, and re-probing would cost a failing
	// call per block on every node that lacks them.
	capabilityMu             sync.Mutex
	blockReceiptsUnsupported bool
	traceMode                traceMode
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
		rpc:                 rpc,
		chainID:             new(big.Int).Set(config.ChainID),
		requireSafeTag:      config.RequireSafeTag,
		requireFinalizedTag: config.RequireFinalizedTag,
		clock:               clock,
		logger:              logger,
		headsMemoWindow:     config.HeadsMemoWindow,
	}, nil
}

// Heads returns the node's observed/safe/finalized heads, reusing the previous
// answer for up to the configured memo window (see DefaultHeadsMemoWindow for
// why that is safe).
func (s *RPCSource) Heads(ctx context.Context) (Heads, error) {
	s.headsMu.Lock()
	defer s.headsMu.Unlock()
	now := s.clock()
	if s.headsHeld && s.headsMemoWindow > 0 && !now.Before(s.headsAt) && now.Sub(s.headsAt) <= s.headsMemoWindow {
		return s.heads, nil
	}
	heads, err := s.readHeads(ctx, now)
	if err != nil {
		return Heads{}, err
	}
	s.heads, s.headsAt, s.headsHeld = heads, now, true
	return heads, nil
}

func (s *RPCSource) readHeads(ctx context.Context, now time.Time) (Heads, error) {
	position, err := s.rpc.BlockNumber(ctx)
	if err != nil {
		return Heads{}, fmt.Errorf("read observed EVM head: %w", err)
	}
	observedHeader, err := s.rpc.HeaderByNumber(ctx, new(big.Int).SetUint64(position))
	if err != nil {
		return Heads{}, fmt.Errorf("read observed EVM header %d: %w", position, err)
	}
	observed, err := checkedHeaderHead("observed", position, observedHeader)
	if err != nil {
		return Heads{}, err
	}

	heads := Heads{Observed: observed, ObservedAt: now.UTC()}
	heads.Safe, err = s.optionalTaggedHead(ctx, "safe", big.NewInt(int64(gethrpc.SafeBlockNumber)), s.requireSafeTag)
	if err != nil {
		return Heads{}, err
	}
	heads.Finalized, err = s.optionalTaggedHead(ctx, "finalized", big.NewInt(int64(gethrpc.FinalizedBlockNumber)), s.requireFinalizedTag)
	if err != nil {
		return Heads{}, err
	}
	if heads.Safe != nil && heads.Safe.Position > heads.Observed.Position {
		return Heads{}, errors.New("safe EVM head is ahead of observed head")
	}
	if heads.Finalized != nil && heads.Finalized.Position > heads.Observed.Position {
		return Heads{}, errors.New("finalized EVM head is ahead of observed head")
	}
	if heads.Safe != nil && heads.Finalized != nil && heads.Finalized.Position > heads.Safe.Position {
		return Heads{}, errors.New("finalized EVM head is ahead of safe head")
	}
	return heads, nil
}

func (s *RPCSource) optionalTaggedHead(ctx context.Context, name string, tag *big.Int, required bool) (*Head, error) {
	header, err := s.rpc.HeaderByNumber(ctx, tag)
	if err != nil {
		if !required {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s EVM head: %w", name, err)
	}
	if header == nil {
		if !required {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s EVM head: empty response", name)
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

func checkedHeaderHead(name string, expected uint64, header *types.Header) (Head, error) {
	if header == nil || header.Number == nil || !header.Number.IsUint64() {
		return Head{}, fmt.Errorf("read %s EVM head: invalid header", name)
	}
	if header.Number.Uint64() != expected {
		return Head{}, fmt.Errorf("read %s EVM head: position %d differs from requested %d", name, header.Number.Uint64(), expected)
	}
	hash := header.Hash()
	if hash == (common.Hash{}) {
		return Head{}, fmt.Errorf("read %s EVM head: zero block hash", name)
	}
	return Head{Position: expected, Hash: canonicalHash(hash)}, nil
}

// Header returns an authoritative node header without fetching the block body
// or any transaction receipts.
func (s *RPCSource) Header(ctx context.Context, position uint64) (BlockHeader, error) {
	if position > math.MaxInt64 {
		return BlockHeader{}, errors.New("EVM block position exceeds persistence range")
	}
	header, err := s.rpc.HeaderByNumber(ctx, new(big.Int).SetUint64(position))
	if err != nil {
		return BlockHeader{}, fmt.Errorf("read EVM block header %d: %w", position, err)
	}
	head, err := checkedHeaderHead("block", position, header)
	if err != nil {
		return BlockHeader{}, fmt.Errorf("read EVM block header %d: %w", position, err)
	}
	if position > 0 && header.ParentHash == (common.Hash{}) {
		return BlockHeader{}, fmt.Errorf("read EVM block header %d: zero parent hash", position)
	}
	if header.Time > math.MaxInt64 {
		return BlockHeader{}, fmt.Errorf("read EVM block header %d: timestamp exceeds persistence range", position)
	}
	return BlockHeader{
		Position: position, Hash: head.Hash,
		ParentHash: canonicalHash(header.ParentHash),
		BlockTime:  time.Unix(int64(header.Time), 0).UTC(),
	}, nil
}

// Block reads one block, its receipts and (where the node can trace) its
// internal native transfers, in three node calls on a node with RawRPC.
func (s *RPCSource) Block(ctx context.Context, position uint64) (BlockEnvelope, error) {
	if position > math.MaxInt64 {
		return BlockEnvelope{}, errors.New("EVM block position exceeds persistence range")
	}
	block, err := s.readBlock(ctx, position)
	if err != nil {
		return BlockEnvelope{}, fmt.Errorf("read EVM block %d: %w", position, err)
	}
	receipts, err := s.blockReceipts(ctx, position, block)
	if err != nil {
		return BlockEnvelope{}, fmt.Errorf("read EVM block %d receipts: %w", position, err)
	}
	transfers, err := s.blockInternalTransfers(ctx, position, block, receipts)
	if err != nil {
		return BlockEnvelope{}, fmt.Errorf("read EVM block %d traces: %w", position, err)
	}

	envelope := BlockEnvelope{
		Position:     position,
		Hash:         canonicalHash(block.hash),
		ParentHash:   canonicalHash(block.parentHash),
		BlockTime:    time.Unix(int64(block.time), 0).UTC(),
		Observations: make([]Observation, 0, len(block.transactions)),
	}
	for index, transaction := range block.transactions {
		var internal []InternalTransfer
		if transfers != nil {
			internal = transfers[index]
		}
		observation, observationErr := s.observation(block.hash, position, uint64(index), transaction, receipts[index], internal)
		if observationErr != nil {
			return BlockEnvelope{}, fmt.Errorf("EVM block %d transaction %d: %w", position, index, observationErr)
		}
		envelope.Observations = append(envelope.Observations, observation)
	}
	return envelope, nil
}

// blockRead is one block as the node reported it, with its transactions
// already reduced to what the observation builder reads.
type blockRead struct {
	hash         common.Hash
	parentHash   common.Hash
	time         uint64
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
		hash: block.Hash(), parentHash: block.ParentHash(), time: block.Time(),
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

// typedTransaction reduces a go-ethereum transaction to the node fields the
// observation builder reads, recovering the sender locally. The chain-ID
// check must run before recovery: the configured signer would otherwise
// report a foreign-chain signature as an unrecoverable sender.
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
		Hash: transaction.Hash(), From: sender, To: transaction.To(), Value: transaction.Value(),
		Input: transaction.Data(), GasPrice: transaction.GasPrice(), ChainID: chainID,
	}, nil
}

// TransactionByHash reads one transaction straight from the node.
//
// The historical importer uses an indexer only to learn WHICH transaction to
// read; every value it then writes comes from here. Native value is the node's
// eth_getTransactionByHash value, ERC-20 effects come from the node receipt's
// own logs, and success is the receipt status — so an indexer that reports a
// different amount, asset, recipient, log set or outcome changes nothing about
// what is written.
//
// The header read is not redundant with the receipt: it is what proves the
// receipt's block is the canonical block at that height, and therefore that
// this transaction is on the chain the scanner is following rather than in an
// orphaned one the node still serves by hash.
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

	receipt, err := s.rpc.TransactionReceipt(ctx, requested)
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
		receipt.BlockHash, receipt.BlockNumber.Uint64(), uint64(receipt.TransactionIndex), converted, receipt, nil,
	)
	if err != nil {
		return CanonicalTransactionEvidence{}, fmt.Errorf("EVM transaction %s: %w", hash, err)
	}
	return CanonicalTransactionEvidence{
		Observation: observation,
		BlockTime:   time.Unix(int64(header.Time), 0).UTC(),
	}, nil
}

// nodeTransaction is the part of a node transaction the observation builder
// reads. It is deliberately not *types.Transaction: go-ethereum refuses to
// decode transaction types it does not know (bor's 0x7f state-sync, Polygon
// block 93117280), and a block the source cannot read is a chain that never
// advances. On the raw path every field is the node's own answer, including
// From: the node recovered the signer, and for a system transaction that has
// no signature it reports the zero address, which the decoder accepts.
type nodeTransaction struct {
	Hash     common.Hash
	From     common.Address
	To       *common.Address
	Value    *big.Int
	Input    []byte
	GasPrice *big.Int // fee fallback when a receipt omits effectiveGasPrice
	ChainID  *big.Int // nil when the node reports none (unprotected legacy, system transactions)
}

// observation is the single place a node transaction plus its receipt becomes
// a canonical Observation. The raw block walk, the typed block walk and the
// by-hash read all go through it, so history and live cannot drift apart by
// editing one of them.
func (s *RPCSource) observation(
	blockHash common.Hash,
	blockNumber uint64,
	index uint64,
	transaction nodeTransaction,
	receipt *types.Receipt,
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

	fee, err := completeFeeAtomic(transaction.GasPrice, receipt)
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

	// A reverted transaction credits nothing but its fee, so its logs are not
	// carried: Polygon's bor emits LogFeeTransfer from the MRC20 contract
	// 0x...1010 on every transaction, reverted or not (block 93117280,
	// transaction 13), and the decoder's reverted-means-no-logs rule stands.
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

func completeFeeAtomic(gasPrice *big.Int, receipt *types.Receipt) (*big.Int, error) {
	price := receipt.EffectiveGasPrice
	if price == nil {
		price = gasPrice
	}
	if price == nil || price.Sign() < 0 {
		return nil, errors.New("receipt has no valid effective gas price")
	}
	fee := new(big.Int).Mul(new(big.Int).SetUint64(receipt.GasUsed), price)
	if receipt.BlobGasUsed > 0 {
		if receipt.BlobGasPrice == nil || receipt.BlobGasPrice.Sign() < 0 {
			return nil, errors.New("blob receipt has no valid blob gas price")
		}
		blobFee := new(big.Int).Mul(new(big.Int).SetUint64(receipt.BlobGasUsed), receipt.BlobGasPrice)
		fee.Add(fee, blobFee)
	}
	return fee, nil
}

func canonicalHash(value common.Hash) string {
	return value.Hex()
}

func canonicalAddress(value common.Address) string {
	return strings.ToLower(value.Hex())
}
