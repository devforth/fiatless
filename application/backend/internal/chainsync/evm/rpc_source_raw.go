package evm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

// receiptWorkers bounds the concurrent eth_getTransactionReceipt calls of the
// per-transaction fallback used when a node has no eth_getBlockReceipts. The
// measured cost of the sequential read, the pool and eth_getBlockReceipts on
// a 339-transaction block is recorded on TestNetworkBlockReadCost in
// pkg/blockchains/ethereum/utils/client. A wider fan-out trips hosted rate
// limits sooner than it saves time.
const receiptWorkers = 8

// rpcTransaction is the node's eth_getBlockByNumber transaction object,
// decoded field by field so a type go-ethereum does not know is carried
// through instead of refused. The identity fields are optional on the wire
// and checked against the block when present.
type rpcTransaction struct {
	Hash             common.Hash     `json:"hash"`
	From             common.Address  `json:"from"`
	To               *common.Address `json:"to"`
	Value            *hexutil.Big    `json:"value"`
	Input            hexutil.Bytes   `json:"input"`
	Type             hexutil.Uint64  `json:"type"`
	GasPrice         *hexutil.Big    `json:"gasPrice"`
	ChainID          *hexutil.Big    `json:"chainId"`
	BlockHash        *common.Hash    `json:"blockHash"`
	BlockNumber      *hexutil.Big    `json:"blockNumber"`
	TransactionIndex *hexutil.Uint64 `json:"transactionIndex"`
}

func (t rpcTransaction) node(blockHash common.Hash, position uint64, index int) (nodeTransaction, error) {
	if t.Hash == (common.Hash{}) {
		return nodeTransaction{}, errors.New("zero transaction hash")
	}
	if t.BlockHash != nil && *t.BlockHash != blockHash {
		return nodeTransaction{}, fmt.Errorf("transaction %s names block %s", t.Hash.Hex(), t.BlockHash.Hex())
	}
	if t.BlockNumber != nil && (!t.BlockNumber.ToInt().IsUint64() || t.BlockNumber.ToInt().Uint64() != position) {
		return nodeTransaction{}, fmt.Errorf("transaction %s names block number %s", t.Hash.Hex(), t.BlockNumber.ToInt())
	}
	if t.TransactionIndex != nil && uint64(*t.TransactionIndex) != uint64(index) {
		return nodeTransaction{}, fmt.Errorf("transaction %s reports index %d at position %d", t.Hash.Hex(), uint64(*t.TransactionIndex), index)
	}
	if t.Value == nil {
		return nodeTransaction{}, fmt.Errorf("transaction %s has no value", t.Hash.Hex())
	}
	converted := nodeTransaction{
		Hash: t.Hash, From: t.From, To: t.To, Value: new(big.Int).Set(t.Value.ToInt()), Input: []byte(t.Input),
	}
	if t.GasPrice != nil {
		converted.GasPrice = new(big.Int).Set(t.GasPrice.ToInt())
	}
	if t.ChainID != nil {
		converted.ChainID = new(big.Int).Set(t.ChainID.ToInt())
	}
	return converted, nil
}

func (s *RPCSource) readRawBlock(ctx context.Context, raw RawRPC, position uint64) (blockRead, error) {
	var payload json.RawMessage
	if err := raw.CallContext(ctx, &payload, "eth_getBlockByNumber", hexutil.EncodeUint64(position), true); err != nil {
		return blockRead{}, err
	}
	if len(payload) == 0 || string(payload) == "null" {
		return blockRead{}, errors.New("node has no block at this position")
	}
	var header types.Header
	if err := json.Unmarshal(payload, &header); err != nil {
		return blockRead{}, fmt.Errorf("decode block header: %w", err)
	}
	var body struct {
		Hash         common.Hash      `json:"hash"`
		Transactions []rpcTransaction `json:"transactions"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return blockRead{}, fmt.Errorf("decode block transactions: %w", err)
	}
	if header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != position {
		return blockRead{}, fmt.Errorf("node returned position %s", header.Number)
	}
	// The hash the node reports is the identity receipts and child blocks
	// name; the header we hold must be the one that produced it, or every
	// later check compares against a block the chain does not have.
	if computed := header.Hash(); computed != body.Hash {
		return blockRead{}, fmt.Errorf("node block hash %s differs from the hash of its header %s", body.Hash.Hex(), computed.Hex())
	}
	if body.Hash == (common.Hash{}) {
		return blockRead{}, errors.New("zero hash")
	}
	if position > 0 && header.ParentHash == (common.Hash{}) {
		return blockRead{}, errors.New("zero parent hash")
	}
	if header.Time > math.MaxInt64 {
		return blockRead{}, errors.New("timestamp exceeds persistence range")
	}
	read := blockRead{
		hash: body.Hash, parentHash: header.ParentHash, time: header.Time,
		transactions: make([]nodeTransaction, 0, len(body.Transactions)),
	}
	for index, transaction := range body.Transactions {
		converted, err := transaction.node(body.Hash, position, index)
		if err != nil {
			return blockRead{}, fmt.Errorf("transaction %d: %w", index, err)
		}
		read.transactions = append(read.transactions, converted)
	}
	return read, nil
}

// blockReceipts returns one receipt per transaction, index-aligned. A node
// with eth_getBlockReceipts answers in one call; a node without it (the
// method is missing, not failing) is remembered and read one receipt per
// transaction through a bounded worker pool.
func (s *RPCSource) blockReceipts(ctx context.Context, position uint64, block blockRead) ([]*types.Receipt, error) {
	raw, ok := s.rpc.(RawRPC)
	if ok && !s.blockReceiptsDisabled() {
		receipts, err := s.readBlockReceipts(ctx, raw, position, block)
		switch {
		case err == nil:
			return receipts, nil
		case isUnsupportedMethod(err):
			s.disableBlockReceipts(err)
		default:
			return nil, err
		}
	}
	return s.receiptsOneByOne(ctx, block.transactions)
}

func (s *RPCSource) readBlockReceipts(ctx context.Context, raw RawRPC, position uint64, block blockRead) ([]*types.Receipt, error) {
	var payload json.RawMessage
	if err := raw.CallContext(ctx, &payload, "eth_getBlockReceipts", hexutil.EncodeUint64(position)); err != nil {
		return nil, fmt.Errorf("eth_getBlockReceipts: %w", err)
	}
	var receipts []*types.Receipt
	if err := decodeResult(payload, &receipts); err != nil {
		return nil, fmt.Errorf("eth_getBlockReceipts: %w", err)
	}
	if len(receipts) != len(block.transactions) {
		return nil, fmt.Errorf("node returned %d receipts for %d transactions", len(receipts), len(block.transactions))
	}
	for index, receipt := range receipts {
		if receipt != nil && receipt.TxHash != block.transactions[index].Hash {
			return nil, fmt.Errorf("receipt %d is for transaction %s, block has %s", index, receipt.TxHash.Hex(), block.transactions[index].Hash.Hex())
		}
	}
	return receipts, nil
}

func (s *RPCSource) blockReceiptsDisabled() bool {
	s.capabilityMu.Lock()
	defer s.capabilityMu.Unlock()
	return s.blockReceiptsUnsupported
}

func (s *RPCSource) disableBlockReceipts(cause error) {
	s.capabilityMu.Lock()
	defer s.capabilityMu.Unlock()
	if s.blockReceiptsUnsupported {
		return
	}
	s.blockReceiptsUnsupported = true
	s.logger.Info("EVM node has no eth_getBlockReceipts; reading receipts one per transaction",
		"chain_id", s.chainID.String(), "cause", cause.Error())
}

// receiptsOneByOne reads receipts through receiptWorkers concurrent calls and
// returns them in transaction order. The first failure cancels the rest.
func (s *RPCSource) receiptsOneByOne(ctx context.Context, transactions []nodeTransaction) ([]*types.Receipt, error) {
	receipts := make([]*types.Receipt, len(transactions))
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		group    sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		firstIdx int
	)
	slots := make(chan struct{}, receiptWorkers)
	for index := range transactions {
		if workCtx.Err() != nil {
			break
		}
		slots <- struct{}{}
		group.Add(1)
		go func(index int) {
			defer group.Done()
			defer func() { <-slots }()
			receipt, err := s.rpc.TransactionReceipt(workCtx, transactions[index].Hash)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr, firstIdx = err, index
				}
				mu.Unlock()
				cancel()
				return
			}
			receipts[index] = receipt
		}(index)
	}
	group.Wait()
	if firstErr != nil {
		return nil, fmt.Errorf("transaction %d receipt: %w", firstIdx, firstErr)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return receipts, nil
}

// resultMessageError is a JSON-RPC result that is a string where an array
// was expected. Some hosted providers answer an unsupported method with a
// successful response whose result is the refusal text.
type resultMessageError struct{ message string }

func (e *resultMessageError) Error() string {
	return "node answered with a message instead of a result: " + e.message
}

// decodeResult decodes a raw JSON-RPC result into target, surfacing a string
// result as resultMessageError so the capability probe can classify it.
func decodeResult(payload json.RawMessage, target any) error {
	if len(payload) > 0 && payload[0] == '"' {
		var message string
		if err := json.Unmarshal(payload, &message); err == nil {
			return &resultMessageError{message: message}
		}
	}
	if len(payload) == 0 || string(payload) == "null" {
		return nil
	}
	return json.Unmarshal(payload, target)
}

// unsupportedPhrases are how nodes and hosted providers say "not this
// method", observed on: geth/bor/erigon (-32601 "the method X does not
// exist/is not available"), 1rpc (-32600 "Method X not allowed"), drpc's free
// tier (HTTP 400 "method is not available on free plan"), zan.top (a string
// result "Method X is not available for unregistered accounts").
var unsupportedPhrases = []string{
	"method not found", "does not exist", "not available", "not allowed",
	"not supported", "unsupported", "not whitelisted", "not enabled",
}

func unsupportedPhrase(message string) bool {
	message = strings.ToLower(message)
	for _, phrase := range unsupportedPhrases {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}

// isUnsupportedMethod reports whether err says the node does not offer the
// method, as opposed to failing to answer it. Only the former may switch a
// capability off: a timeout, a rate limit or a 5xx is a retry, never a reason
// to read receipts one at a time or stop seeing internal transfers.
//
// HTTP statuses are read from go-ethereum's HTTPError (plain client) and from
// the restricted transport's opaque status error (production client). The
// restricted transport drops the body, so a provider that refuses a method
// with HTTP 400 plus a body can only be classified through the plain client.
func isUnsupportedMethod(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr gethrpc.Error
	if errors.As(err, &rpcErr) {
		return rpcErr.ErrorCode() == -32601 || unsupportedPhrase(rpcErr.Error())
	}
	var httpErr gethrpc.HTTPError
	if errors.As(err, &httpErr) {
		return isUnsupportedStatus(httpErr.StatusCode) ||
			(httpErr.StatusCode == http.StatusBadRequest && unsupportedPhrase(string(httpErr.Body)))
	}
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) {
		return isUnsupportedStatus(status.HTTPStatusCode())
	}
	var message *resultMessageError
	if errors.As(err, &message) {
		return unsupportedPhrase(message.message)
	}
	return false
}

func isUnsupportedStatus(code int) bool {
	return code == http.StatusForbidden || code == http.StatusNotFound ||
		code == http.StatusMethodNotAllowed || code == http.StatusNotImplemented
}
