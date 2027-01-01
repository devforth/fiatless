package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// A wider fan-out trips hosted rate limits sooner than it saves time.
const receiptWorkers = 8

// geth's core/history.PrunedHistoryError: the node expired that block's body or receipts.
const prunedHistoryCode = 4444

// A block or its receipts answered past the client's ceiling, more than such an answer holds below some 265M gas.
const NodeResponseTooLarge = "evm_node_response_too_large"

func namedHistoryError(err error) error {
	var rpcErr gethrpc.Error
	if errors.As(err, &rpcErr) && rpcErr.ErrorCode() == prunedHistoryCode {
		return &scan.ReadFailure{Reason: NodeHistoryUnavailable, Err: err}
	}
	if errors.Is(err, httpclient.ErrResponseTooLarge) {
		return &scan.ReadFailure{Reason: NodeResponseTooLarge, Err: err}
	}
	return err
}

// Decoded field by field so an unknown transaction type is carried, not refused.
type rpcTransaction struct {
	Hash             common.Hash     `json:"hash"`
	From             *common.Address `json:"from"`
	To               *common.Address `json:"to"`
	Nonce            json.RawMessage `json:"nonce"`
	Value            *hexutil.Big    `json:"value"`
	Input            hexutil.Bytes   `json:"input"`
	Type             hexutil.Uint64  `json:"type"`
	GasPrice         *hexutil.Big    `json:"gasPrice"`
	ChainID          *hexutil.Big    `json:"chainId"`
	V                json.RawMessage `json:"v"`
	BlockHash        *common.Hash    `json:"blockHash"`
	BlockNumber      *hexutil.Big    `json:"blockNumber"`
	TransactionIndex *hexutil.Uint64 `json:"transactionIndex"`
	// What the signature commits to, derived as the entry decodes.
	signedChain *big.Int
	nonce       *hexutil.Uint64
}

// Decoded one at a time, each refused at once without a field its conversion needs: a node's list of incomplete
// entries would otherwise decode whole first, some 140 times its size.
type rpcTransactions []rpcTransaction

func (list *rpcTransactions) UnmarshalJSON(data []byte) error {
	// A repeated key keeps its last list, as a plain slice would.
	*list = nil
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil {
		return err
	} else if token != json.Delim('[') {
		return fmt.Errorf("transactions is %v, not an array", token)
	}
	for decoder.More() {
		var transaction rpcTransaction
		if err := decoder.Decode(&transaction); err != nil {
			return err
		}
		if err := transaction.complete(); err != nil {
			return fmt.Errorf("transaction %d: %w", len(*list), err)
		}
		*list = append(*list, transaction)
	}
	_, err := decoder.Token()
	return err
}

func (t *rpcTransaction) complete() (err error) {
	switch {
	case t.Hash == (common.Hash{}):
		return errors.New("zero transaction hash")
	case t.From == nil:
		return fmt.Errorf("transaction %s has no sender", t.Hash.Hex())
	case t.Value == nil:
		return fmt.Errorf("transaction %s has no value", t.Hash.Hex())
	}
	if err := t.known(t.Nonce, "nonce", &t.nonce); err != nil {
		return err
	}
	t.signedChain, err = t.signedChainID()
	return err
}

// For an entry complete accepted as it decoded.
func (t rpcTransaction) node(blockHash common.Hash, position uint64, index int) (nodeTransaction, error) {
	if t.BlockHash != nil && *t.BlockHash != blockHash {
		return nodeTransaction{}, fmt.Errorf("transaction %s names block %s", t.Hash.Hex(), t.BlockHash.Hex())
	}
	if t.BlockNumber != nil && (!t.BlockNumber.ToInt().IsUint64() || t.BlockNumber.ToInt().Uint64() != position) {
		return nodeTransaction{}, fmt.Errorf("transaction %s names block number %s", t.Hash.Hex(), t.BlockNumber.ToInt())
	}
	if t.TransactionIndex != nil && uint64(*t.TransactionIndex) != uint64(index) { //nolint:gosec // G115: a slice index
		return nodeTransaction{}, fmt.Errorf("transaction %s reports index %d at position %d", t.Hash.Hex(), uint64(*t.TransactionIndex), index)
	}
	converted := nodeTransaction{
		Hash: t.Hash, From: *t.From, To: t.To, Nonce: (*uint64)(t.nonce), Value: new(big.Int).Set(t.Value.ToInt()),
		Input: []byte(t.Input), ChainID: t.signedChain,
	}
	if t.GasPrice != nil {
		converted.GasPrice = new(big.Int).Set(t.GasPrice.ToInt())
	}
	return converted, nil
}

// Reads a field as go-ethereum does, which refuses a malformed one on the types it decodes; any other type is carried
// whatever it holds, and into stays nil.
func (t rpcTransaction) known(raw json.RawMessage, name string, into any) error {
	if t.Type > types.SetCodeTxType || raw == nil {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		// The provider's raw bytes: bounded, and made valid UTF-8.
		shown := strings.ToValidUTF8(string(raw[:min(len(raw), 66)]), "?")
		return fmt.Errorf("type %d transaction %s reports a malformed %s %s: %w", t.Type, t.Hash.Hex(), name, shown, err)
	}
	return nil
}

// The chain ID the signature commits to, derived as the typed path derives it.
func (t rpcTransaction) signedChainID() (*big.Int, error) {
	var v *hexutil.Big
	if err := t.known(t.V, "v", &v); err != nil {
		return nil, err
	}
	switch t.Type {
	case types.LegacyTxType:
		// v decides: a node may write chainId 0x0 on an unprotected (v 27/28) transaction.
		if v == nil {
			return nil, fmt.Errorf("legacy transaction %s reports no v", t.Hash.Hex())
		}
		legacy := types.NewTx(&types.LegacyTx{V: v.ToInt()})
		if !legacy.Protected() {
			return nil, nil
		}
		return legacy.ChainId(), nil
	case types.AccessListTxType, types.DynamicFeeTxType, types.BlobTxType, types.SetCodeTxType:
		if t.ChainID == nil {
			return nil, fmt.Errorf("type %d transaction %s reports no chain ID", t.Type, t.Hash.Hex())
		}
	}
	// A type go-ethereum cannot decode is taken at the node's word.
	if t.ChainID == nil {
		return nil, nil
	}
	return new(big.Int).Set(t.ChainID.ToInt()), nil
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
		Transactions *rpcTransactions `json:"transactions"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return blockRead{}, fmt.Errorf("decode block transactions: %w", err)
	}
	if header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != position {
		return blockRead{}, fmt.Errorf("node returned position %s", header.Number)
	}
	if computed := header.Hash(); computed != body.Hash {
		return blockRead{}, fmt.Errorf("node block hash %s differs from the hash of its header %s", body.Hash.Hex(), computed.Hex())
	}
	// As go-ethereum's typed client checks: the list against the empty root alone, the root itself unrecomputed.
	if body.Transactions == nil {
		return blockRead{}, errors.New("node block has no transactions list, not even an empty one")
	}
	if listed, empty := len(*body.Transactions), header.TxHash == types.EmptyTxsHash; (listed == 0) != empty {
		return blockRead{}, fmt.Errorf("node block lists %d transactions under transactions root %s", listed,
			header.TxHash.Hex())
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
		hash: body.Hash, parentHash: header.ParentHash, time: header.Time, gasLimit: header.GasLimit,
		transactions: make([]nodeTransaction, 0, len(*body.Transactions)),
	}
	for index, transaction := range *body.Transactions {
		converted, err := transaction.node(body.Hash, position, index)
		if err != nil {
			return blockRead{}, fmt.Errorf("transaction %d: %w", index, err)
		}
		read.transactions = append(read.transactions, converted)
	}
	return read, nil
}

// An empty LOG0 is the densest receipt per gas: some 380 bytes of JSON for 375 gas. Twice that, and a floor for
// the receipts themselves, so no honest block reaches it; past one answer's ceiling (the client's MaxAnswerBytes,
// which imports this package in its tests), that ceiling.
const (
	receiptBytesPerGas = 2
	receiptBytesFloor  = 4 << 20
	answerCeiling      = 256 << 20
)

// What one block's receipts may hold, read whole or one at a time.
func receiptsBudget(gasLimit uint64) int64 {
	if gasLimit >= (answerCeiling-receiptBytesFloor)/receiptBytesPerGas {
		return answerCeiling
	}
	return receiptBytesFloor + int64(gasLimit)*receiptBytesPerGas
}

// Falls back to per-transaction receipts only when the method is missing or refused, not failing. A read ahead keeps
// its own share; a step's read holds the block's receipts to the budget its gas limit gives.
func (s *RPCSource) blockReceipts(
	ctx context.Context, block blockRead,
) ([]*types.Receipt, []rollupReceiptFields, error) {
	if httpclient.ReadBudgetOf(ctx) != nil {
		return s.budgetedReceipts(ctx, block)
	}
	budget := receiptsBudget(block.gasLimit)
	receipts, rollup, err := s.budgetedReceipts(httpclient.WithReadBudget(ctx, budget), block)
	if errors.Is(err, httpclient.ErrOverReadBudget) {
		return nil, nil, &scan.ReadFailure{Reason: NodeResponseTooLarge, Err: fmt.Errorf(
			"the receipts of %d transactions passed the %d bytes a block of gas limit %d holds: %w",
			len(block.transactions), budget, block.gasLimit, err)}
	}
	return receipts, rollup, err
}

func (s *RPCSource) budgetedReceipts(
	ctx context.Context, block blockRead,
) ([]*types.Receipt, []rollupReceiptFields, error) {
	raw, ok := s.rpc.(RawRPC)
	if ok && !s.blockReceiptsDisabled() {
		receipts, rollup, err := s.readBlockReceipts(ctx, raw, block)
		if err == nil {
			return receipts, rollup, nil
		}
		switch answerOf(err, "eth_getBlockReceipts") {
		case answerMissing:
			s.disableBlockReceipts()
		case answerFailed:
			return nil, nil, err
		}
		// answerRefused: one at a time for this block only.
	}
	return s.receiptsOneByOne(ctx, block.transactions)
}

func (s *RPCSource) readBlockReceipts(
	ctx context.Context, raw RawRPC, block blockRead,
) ([]*types.Receipt, []rollupReceiptFields, error) {
	receipts := make([]*types.Receipt, 0, len(block.transactions))
	rollup := make([]rollupReceiptFields, 0, len(block.transactions))
	// By hash, never number: a load-balanced provider can pair one fork's block with another's receipts.
	err := s.streamCall(ctx, raw, "eth_getBlockReceipts", []any{block.hash}, func(stream *httpclient.JSONStream) error {
		return readTraceList(stream, func() error {
			index := len(receipts)
			if index == len(block.transactions) {
				// A read that failed after the last receipt also reads as one more.
				if _, err := stream.Token(); err != nil {
					return err
				}
				return fmt.Errorf("%w: more than %d receipts", httpclient.ErrTooManyRows, index)
			}
			receipt, fields, err := readReceipt(stream)
			if err != nil {
				return fmt.Errorf("receipt %d: %w", index, err)
			}
			if receipt != nil && receipt.TxHash != block.transactions[index].Hash {
				return fmt.Errorf("receipt %d is for transaction %s, block has %s", index, receipt.TxHash.Hex(), block.transactions[index].Hash.Hex())
			}
			receipts, rollup = append(receipts, receipt), append(rollup, fields)
			return nil
		})
	})
	if err != nil {
		return nil, nil, err
	}
	if len(receipts) == 0 && len(block.transactions) > 0 {
		return nil, nil, &scan.ReadFailure{Reason: NodeHistoryUnavailable,
			Err: fmt.Errorf("node returned 0 receipts for %d transactions", len(block.transactions))}
	}
	if len(receipts) != len(block.transactions) {
		return nil, nil, fmt.Errorf("node returned %d receipts for %d transactions", len(receipts), len(block.transactions))
	}
	return receipts, rollup, nil
}

// A receipt has some twenty keys of its own.
const receiptKeyBytes = 1 << 20

// One receipt, its logs read one at a time and only those keepLog names held; null is no receipt.
func readReceipt(stream *httpclient.JSONStream) (*types.Receipt, rollupReceiptFields, error) {
	var receipt types.Receipt
	var rollup rollupReceiptFields
	var logs []*types.Log
	var indexes []uint
	readLog := func() error {
		var read *receiptLog
		if err := stream.Decode(&read); err != nil {
			return err
		}
		log, err := read.log()
		if err != nil {
			return err
		}
		if log != nil {
			indexes = append(indexes, log.Index)
		}
		if len(logs) == 0 || keepLog(log, logs[0]) {
			logs = append(logs, log)
		}
		return nil
	}
	// The receipt without its logs, its keys in the order they came: encoding/json keeps the last of a repeated one.
	rest, keys := []byte{'{'}, 0
	null, err := stream.Value(func(*httpclient.JSONStream) error {
		return traceObject(stream, func(key string) error {
			// Escaping can make a key six times longer. Its value may be long: revert data in a failed one's receipt.
			if keys += len(key); keys > receiptKeyBytes {
				return fmt.Errorf("%w: a receipt's keys alone pass %d bytes", httpclient.ErrResponseTooLarge, receiptKeyBytes)
			}
			name, err := json.Marshal(key)
			if err != nil {
				return err
			}
			var value json.RawMessage
			// As encoding/json matches a key.
			if strings.EqualFold(key, "logs") {
				logs, indexes, value = nil, nil, json.RawMessage("[]")
				none, err := stream.Value(func(*httpclient.JSONStream) error { return stream.Array(readLog) })
				if err != nil {
					return err
				}
				if none {
					value = json.RawMessage("null")
				}
			} else if err := stream.Decode(&value); err != nil {
				return err
			}
			if len(rest) > 1 {
				rest = append(rest, ',')
			}
			rest = append(append(append(rest, name...), ':'), value...)
			return nil
		})
	})
	if null || err != nil {
		return nil, rollup, err
	}
	rest = append(rest, '}')
	if err := json.Unmarshal(rest, &receipt); err != nil {
		return nil, rollup, err
	}
	if err := json.Unmarshal(rest, &rollup); err != nil {
		return nil, rollup, fmt.Errorf("rollup fees: %w", err)
	}
	// The decoder's own check no longer sees the dropped logs; a failed transaction's it never saw.
	if receipt.Status == types.ReceiptStatusSuccessful {
		slices.Sort(indexes)
		for i := 1; i < len(indexes); i++ {
			if indexes[i] == indexes[i-1] {
				return nil, rollup, observationError(fmt.Errorf("duplicate log index %d", indexes[i]))
			}
		}
	}
	receipt.Logs = logs
	return &receipt, rollup, nil
}

// types.Log as nodes write it, decoded in one pass: go-ethereum's own method parses each log three times over.
type receiptLog struct {
	Address     *common.Address `json:"address"`
	Topics      []common.Hash   `json:"topics"`
	Data        *hexutil.Bytes  `json:"data"`
	BlockNumber hexutil.Uint64  `json:"blockNumber"`
	TxHash      *common.Hash    `json:"transactionHash"`
	TxIndex     hexutil.Uint    `json:"transactionIndex"`
	BlockHash   common.Hash     `json:"blockHash"`
	Index       *hexutil.Uint   `json:"logIndex"`
	Removed     bool            `json:"removed"`
}

func (l *receiptLog) log() (*types.Log, error) {
	switch {
	case l == nil:
		return nil, nil
	case l.Address == nil || l.Topics == nil || l.Data == nil || l.TxHash == nil || l.Index == nil:
		return nil, errors.New("a log has no address, topics, data, transaction hash or index")
	}
	return &types.Log{
		Address: *l.Address, Topics: l.Topics, Data: *l.Data, BlockNumber: uint64(l.BlockNumber), TxHash: *l.TxHash,
		TxIndex: uint(l.TxIndex), BlockHash: l.BlockHash, Index: uint(*l.Index), Removed: l.Removed,
	}, nil
}

// Any other log is dropped only when its receipt's first, always kept, names the same block and transaction: the
// check of that one's identity is then its own.
func keepLog(log, first *types.Log) bool {
	return log == nil || first == nil || log.Removed || erc20Transfer(log) || log.TxHash != first.TxHash ||
		log.TxIndex != first.TxIndex || log.BlockHash != first.BlockHash || log.BlockNumber != first.BlockNumber
}

// A worker goroutine is past the task's recover: a panic reading the node's answer fails this read, not the process.
func (s *RPCSource) recoveredReceipt(
	ctx context.Context, hash common.Hash,
) (receipt *types.Receipt, fields rollupReceiptFields, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			receipt, fields, err = nil, rollupReceiptFields{}, fmt.Errorf("read receipt %s panicked: %v", hash.Hex(), recovered)
		}
	}()
	return s.transactionReceipt(ctx, hash)
}

// Raw when the node speaks it, so an OP-stack receipt keeps its l1Fee.
func (s *RPCSource) transactionReceipt(
	ctx context.Context, hash common.Hash,
) (*types.Receipt, rollupReceiptFields, error) {
	raw, ok := s.rpc.(RawRPC)
	if !ok {
		receipt, err := s.rpc.TransactionReceipt(ctx, hash)
		return receipt, rollupReceiptFields{}, err
	}
	var receipt *types.Receipt
	var rollup rollupReceiptFields
	err := s.streamCall(ctx, raw, "eth_getTransactionReceipt", []any{hash}, func(stream *httpclient.JSONStream) (err error) {
		receipt, rollup, err = readReceipt(stream)
		return err
	})
	if err == nil && receipt == nil {
		// As ethclient answers a null receipt.
		err = ethereum.NotFound
	}
	return receipt, rollup, err
}

func (s *RPCSource) blockReceiptsDisabled() bool {
	s.capabilityMu.Lock()
	defer s.capabilityMu.Unlock()
	return s.blockReceiptsUnsupported
}

// A call per transaction keeps crediting, but on a busy network it can fall behind: the line says what to pick.
func (s *RPCSource) disableBlockReceipts() {
	s.capabilityMu.Lock()
	defer s.capabilityMu.Unlock()
	if s.blockReceiptsUnsupported {
		return
	}
	s.blockReceiptsUnsupported = true
	s.logger.Warn("the node answers no eth_getBlockReceipts, so the scanner reads each transaction's receipt with a "+
		"call of its own and can fall behind a busy network: "+PlanAdvice, "chain_id", s.chainID.String())
}

func (s *RPCSource) receiptsOneByOne(
	ctx context.Context, transactions []nodeTransaction,
) ([]*types.Receipt, []rollupReceiptFields, error) {
	receipts := make([]*types.Receipt, len(transactions))
	rollup := make([]rollupReceiptFields, len(transactions))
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
			receipt, fields, err := s.recoveredReceipt(workCtx, transactions[index].Hash)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr, firstIdx = err, index
				}
				mu.Unlock()
				cancel()
				return
			}
			receipts[index], rollup[index] = receipt, fields
		}(index)
	}
	group.Wait()
	if firstErr != nil {
		return nil, nil, fmt.Errorf("transaction %d receipt: %w", firstIdx, firstErr)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return receipts, rollup, nil
}

// Some hosted providers answer an unsupported method with a string result.
type resultMessageError struct{ message string }

func (e *resultMessageError) Error() string {
	return "node answered with a message instead of a result: " + e.message
}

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

// What a failed call says about the node's support for its method.
type methodAnswer uint8

const (
	answerFailed  methodAnswer = iota // a failure to answer: a timeout, a 5xx, a rate limit, pruned state
	answerRefused                     // names no method (a WAF's 403, a gateway's 404): decides nothing
	answerMissing                     // -32601, or the node names the method as missing
)

var unsupportedPhrases = []string{
	"method not found", "does not exist", "not available", "not allowed",
	"not supported", "unsupported", "not whitelisted", "not enabled",
}

func messageAnswer(message, method string) methodAnswer {
	message = strings.ToLower(message)
	for _, phrase := range unsupportedPhrases {
		if strings.Contains(message, phrase) {
			if strings.Contains(message, strings.ToLower(method)) {
				return answerMissing
			}
			return answerRefused
		}
	}
	return answerFailed
}

// Only answerMissing may switch a capability off. The restricted transport drops the body,
// so a status never names a method there; a 400 with a body is read only through the plain client.
func answerOf(err error, method string) methodAnswer {
	// "historical state not available" is pruned state, not a missing method.
	if err == nil || missingState(err) {
		return answerFailed
	}
	if rpcErr, ok := errors.AsType[gethrpc.Error](err); ok {
		if rpcErr.ErrorCode() == -32601 {
			return answerMissing
		}
		return messageAnswer(rpcErr.Error(), method)
	}
	if httpErr, ok := errors.AsType[gethrpc.HTTPError](err); ok {
		if httpErr.StatusCode == http.StatusBadRequest {
			return messageAnswer(string(httpErr.Body), method)
		}
		return statusAnswer(httpErr.StatusCode)
	}
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) {
		return statusAnswer(status.HTTPStatusCode())
	}
	if message, ok := errors.AsType[*resultMessageError](err); ok {
		return messageAnswer(message.message, method)
	}
	return answerFailed
}

func statusAnswer(code int) methodAnswer {
	if code == http.StatusForbidden || code == http.StatusNotFound ||
		code == http.StatusMethodNotAllowed || code == http.StatusNotImplemented {
		return answerRefused
	}
	return answerFailed
}
