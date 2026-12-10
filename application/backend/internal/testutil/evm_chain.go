package testutil

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

// FakeEVMChain serves one EVM chain over JSON-RPC in two views: an archive that keeps everything, and a pruned
// node that, like PublicNode past its retention, answers no receipts and no state for blocks below its window.
// Headers hash as the chains package's composition node does, so its indexer fake agrees with them.
type FakeEVMChain struct {
	t       *testing.T
	chainID int64
	forkAt  uint64
	salt    int64

	mu           sync.Mutex
	head         uint64
	finalizedLag uint64
	retain       uint64
	headers      []*types.Header
	transactions map[uint64]int
	deltas       []fakeDelta
	logs         []types.Log
	refusals     map[string]fakeRPCError
	hideLogs     bool
	logRange     uint64
	stalls       map[string]bool
	onCall       func(method string)
	archive      string
	pruned       string
}

type fakeDelta struct {
	block          uint64
	token, account common.Address
	nonce          bool
	amount         *big.Int
}

type fakeRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func NewFakeEVMChain(t *testing.T, chainID int64, head uint64) *FakeEVMChain {
	t.Helper()
	if chainID <= 0 {
		t.Fatalf("a fake EVM chain needs a positive chain ID, not %d", chainID)
	}
	return &FakeEVMChain{
		t: t, chainID: chainID, head: head, finalizedLag: 2, retain: head + 1,
		transactions: map[uint64]int{}, refusals: map[string]fakeRPCError{},
	}
}

// Fork returns a chain whose blocks match this one's below at and differ from there on; it holds no state or logs.
func (c *FakeEVMChain) Fork(at uint64) *FakeEVMChain {
	c.mu.Lock()
	defer c.mu.Unlock()
	fork := NewFakeEVMChain(c.t, c.chainID, c.head)
	fork.forkAt, fork.salt, fork.finalizedLag = at, 1, c.finalizedLag
	return fork
}

func (c *FakeEVMChain) SetHead(head uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.head = head
}

// The pruned view keeps receipts and state for the newest blocks only.
func (c *FakeEVMChain) Retain(blocks uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retain = blocks
}

func (c *FakeEVMChain) Finalized() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.head - min(c.head, c.finalizedLag)
}

func (c *FakeEVMChain) Hash(position uint64) common.Hash {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.header(position).Hash()
}

// One foreign transaction in the block, so a pruned node's empty receipts answer is a retention answer.
func (c *FakeEVMChain) AddForeignTransaction(block uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.transactions[block]++
}

func (c *FakeEVMChain) Credit(block uint64, account common.Address, wei int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deltas = append(c.deltas, fakeDelta{block: block, account: account, amount: big.NewInt(wei)})
}

func (c *FakeEVMChain) Send(block uint64, account common.Address) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deltas = append(c.deltas, fakeDelta{block: block, account: account, nonce: true, amount: big.NewInt(1)})
}

// A token Transfer log in the block, and the balances it moves; returns the log's block-wide index.
func (c *FakeEVMChain) Transfer(block uint64, token, from, to common.Address, amount int64) uint {
	c.mu.Lock()
	defer c.mu.Unlock()
	index := uint(0)
	for _, log := range c.logs {
		if log.BlockNumber == block {
			index++
		}
	}
	c.logs = append(c.logs, types.Log{
		Address: token, BlockNumber: block, Index: index,
		Topics: []common.Hash{crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)")),
			common.BytesToHash(from.Bytes()), common.BytesToHash(to.Bytes())},
		Data:   common.BigToHash(big.NewInt(amount)).Bytes(),
		TxHash: crypto.Keccak256Hash([]byte(fmt.Sprintf("transfer %d %d", block, index))),
	})
	c.deltas = append(c.deltas,
		fakeDelta{block: block, token: token, account: from, amount: big.NewInt(-amount)},
		fakeDelta{block: block, token: token, account: to, amount: big.NewInt(amount)})
	return index
}

// Every call of method answers this JSON-RPC error.
func (c *FakeEVMChain) Refuse(method string, code int, message string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refusals[method] = fakeRPCError{Code: code, Message: message}
}

// Every call of method waits until its caller gives up, as a node that takes calls and never answers.
func (c *FakeEVMChain) Stall(method string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stalls == nil {
		c.stalls = map[string]bool{}
	}
	c.stalls[method] = true
}

// eth_getLogs answers an empty list, as an endpoint that keeps no log index would.
func (c *FakeEVMChain) HideLogs() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hideLogs = true
}

// eth_getLogs refuses a range wider than blocks, as hosted providers do.
func (c *FakeEVMChain) LimitLogRange(blocks uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logRange = blocks
}

// Runs before each call is answered, outside the chain's lock.
func (c *FakeEVMChain) OnCall(hook func(method string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onCall = hook
}

func (c *FakeEVMChain) ArchiveURL() string { return c.serve(false) }

func (c *FakeEVMChain) PrunedURL() string { return c.serve(true) }

func (c *FakeEVMChain) serve(pruned bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	url := &c.archive
	if pruned {
		url = &c.pruned
	}
	if *url == "" {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c.handle(w, r, pruned)
		}))
		c.t.Cleanup(server.Close)
		*url = server.URL
	}
	return *url
}

type fakeRequest struct {
	ID     json.RawMessage   `json:"id"`
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

type fakeResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *fakeRPCError   `json:"error,omitempty"`
}

func (c *FakeEVMChain) handle(w http.ResponseWriter, r *http.Request, pruned bool) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var requests []fakeRequest
	batch := bytes.HasPrefix(bytes.TrimSpace(body), []byte("["))
	if batch {
		err = json.Unmarshal(body, &requests)
	} else {
		requests = make([]fakeRequest, 1)
		err = json.Unmarshal(body, &requests[0])
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	responses := make([]fakeResponse, 0, len(requests))
	for _, request := range requests {
		c.mu.Lock()
		hook, stalled := c.onCall, c.stalls[request.Method]
		c.mu.Unlock()
		if hook != nil {
			hook(request.Method)
		}
		if stalled {
			<-r.Context().Done()
			return
		}
		result, failure := c.answer(request, pruned)
		response := fakeResponse{JSONRPC: "2.0", ID: request.ID, Result: result, Error: failure}
		if failure == nil && result == nil {
			response.Result = json.RawMessage("null")
		}
		responses = append(responses, response)
	}
	w.Header().Set("Content-Type", "application/json")
	if batch {
		_ = json.NewEncoder(w).Encode(responses)
		return
	}
	_ = json.NewEncoder(w).Encode(responses[0])
}

func (c *FakeEVMChain) answer(request fakeRequest, pruned bool) (any, *fakeRPCError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if refusal, ok := c.refusals[request.Method]; ok {
		return nil, &refusal
	}
	param := func(i int) json.RawMessage {
		if i < len(request.Params) {
			return request.Params[i]
		}
		return nil
	}
	switch request.Method {
	case "eth_chainId":
		return hexutil.EncodeUint64(uint64(c.chainID)), nil //nolint:gosec // G115: NewFakeEVMChain refused IDs below 1
	case "eth_blockNumber":
		return hexutil.EncodeUint64(c.head), nil
	case "eth_getCode":
		return "0x", nil
	case "eth_getBlockByNumber":
		position, ok := c.position(param(0))
		if !ok || position > c.head {
			return nil, nil
		}
		var full bool
		_ = json.Unmarshal(param(1), &full)
		return c.block(position, full), nil
	case "eth_getBlockByHash":
		position, ok := c.position(param(0))
		if !ok {
			return nil, nil
		}
		var full bool
		_ = json.Unmarshal(param(1), &full)
		return c.block(position, full), nil
	case "eth_getBlockReceipts":
		position, ok := c.position(param(0))
		if !ok {
			return nil, nil
		}
		if c.transactions[position] == 0 || (pruned && position+c.retain <= c.head) {
			return []any{}, nil
		}
		return nil, &fakeRPCError{Code: -32000, Message: "this fake models no receipts for a block with transactions"}
	case "eth_getBalance", "eth_getTransactionCount", "eth_call":
		return c.state(request.Method, param(0), param(1), pruned)
	case "eth_getLogs":
		return c.filterLogs(param(0))
	}
	return nil, &fakeRPCError{Code: -32601, Message: "the method " + request.Method + " does not exist/is not available"}
}

func (c *FakeEVMChain) header(position uint64) *types.Header {
	for uint64(len(c.headers)) <= position {
		number := uint64(len(c.headers))
		parent := common.Hash{}
		if number > 0 {
			parent = c.headers[number-1].Hash()
		}
		root := c.chainID
		if number >= c.forkAt {
			root += c.salt
		}
		// A block with transactions has a root other than the empty one, as a node refuses to read otherwise.
		transactions := types.EmptyTxsHash
		if c.transactions[number] > 0 {
			transactions = crypto.Keccak256Hash([]byte(fmt.Sprintf("transactions %d %d", number, c.transactions[number])))
		}
		c.headers = append(c.headers, &types.Header{
			ParentHash: parent, UncleHash: types.EmptyUncleHash,
			Root: common.BigToHash(big.NewInt(root)), TxHash: transactions, ReceiptHash: types.EmptyReceiptsHash,
			Difficulty: big.NewInt(0), Number: new(big.Int).SetUint64(number), GasLimit: 30_000_000,
			Time: 1_700_000_000, Extra: []byte{}, BaseFee: big.NewInt(7),
		})
	}
	return c.headers[position]
}

func (c *FakeEVMChain) block(position uint64, full bool) map[string]any {
	header := c.header(position)
	encoded, err := json.Marshal(header)
	if err != nil {
		c.t.Errorf("marshal header %d: %v", position, err)
	}
	var block map[string]any
	if err := json.Unmarshal(encoded, &block); err != nil {
		c.t.Errorf("decode header %d: %v", position, err)
	}
	transactions := []any{}
	for index := range c.transactions[position] {
		hash := crypto.Keccak256Hash([]byte(fmt.Sprintf("foreign %d %d", position, index)))
		if !full {
			transactions = append(transactions, hash)
			continue
		}
		foreign := common.BytesToAddress(crypto.Keccak256([]byte("foreign sender")))
		transactions = append(transactions, map[string]any{
			"hash": hash, "from": foreign, "to": foreign, "value": "0x1", "input": "0x", "type": "0x0",
			"gas": "0x5208", "gasPrice": "0x7", "nonce": hexutil.EncodeUint64(uint64(index)),
			"v": hexutil.EncodeUint64(uint64(c.chainID)*2 + 35), "r": "0x1", "s": "0x1", //nolint:gosec // G115: NewFakeEVMChain refused IDs below 1
			"blockHash": header.Hash(), "blockNumber": hexutil.EncodeUint64(position),
			"transactionIndex": hexutil.EncodeUint64(uint64(index)),
		})
	}
	block["transactions"] = transactions
	block["uncles"] = []any{}
	return block
}

// A hex number, a tag, a hash, or an EIP-1898 object.
func (c *FakeEVMChain) position(raw json.RawMessage) (uint64, bool) {
	var selector struct {
		BlockHash   *common.Hash `json:"blockHash"`
		BlockNumber string       `json:"blockNumber"`
	}
	if json.Unmarshal(raw, &selector) == nil {
		if selector.BlockHash != nil {
			return c.byHash(*selector.BlockHash)
		}
		return c.tag(selector.BlockNumber)
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return 0, false
	}
	if len(text) == 66 {
		return c.byHash(common.HexToHash(text))
	}
	return c.tag(text)
}

func (c *FakeEVMChain) tag(text string) (uint64, bool) {
	switch text {
	case "latest", "pending", "":
		return c.head, true
	case "safe":
		return c.head - min(c.head, 1), true
	case "finalized":
		return c.head - min(c.head, c.finalizedLag), true
	case "earliest":
		return 0, true
	}
	position, err := strconv.ParseUint(strings.TrimPrefix(text, "0x"), 16, 64)
	return position, err == nil
}

func (c *FakeEVMChain) byHash(hash common.Hash) (uint64, bool) {
	for position := uint64(0); position <= c.head; position++ {
		if c.header(position).Hash() == hash {
			return position, true
		}
	}
	return 0, false
}

func (c *FakeEVMChain) state(method string, first, selector json.RawMessage, pruned bool) (any, *fakeRPCError) {
	position, ok := c.position(selector)
	if !ok || position > c.head {
		return nil, &fakeRPCError{Code: -32000, Message: "header not found"}
	}
	if pruned && position+c.retain <= c.head {
		return nil, &fakeRPCError{Code: -32000, Message: fmt.Sprintf(
			"missing trie node %s (path ) state %s is not available", c.header(position).Root.Hex(),
			c.header(position).Root.Hex())}
	}
	var account, token common.Address
	nonce := method == "eth_getTransactionCount"
	if method == "eth_call" {
		var call struct {
			To    common.Address `json:"to"`
			Input hexutil.Bytes  `json:"input"`
			Data  hexutil.Bytes  `json:"data"`
		}
		if err := json.Unmarshal(first, &call); err != nil {
			return nil, &fakeRPCError{Code: -32602, Message: err.Error()}
		}
		input := call.Input
		if len(input) == 0 {
			input = call.Data
		}
		if len(input) != 36 || !bytes.Equal(input[:4], crypto.Keccak256([]byte("balanceOf(address)"))[:4]) {
			return nil, &fakeRPCError{Code: 3, Message: "execution reverted"}
		}
		token, account = call.To, common.BytesToAddress(input[4:])
	} else if err := json.Unmarshal(first, &account); err != nil {
		return nil, &fakeRPCError{Code: -32602, Message: err.Error()}
	}
	value := new(big.Int)
	for _, delta := range c.deltas {
		if delta.block <= position && delta.account == account && delta.token == token && delta.nonce == nonce {
			value.Add(value, delta.amount)
		}
	}
	if method == "eth_call" {
		return hexutil.Bytes(common.BigToHash(value).Bytes()), nil
	}
	return (*hexutil.Big)(value), nil
}

func (c *FakeEVMChain) filterLogs(raw json.RawMessage) (any, *fakeRPCError) {
	var filter struct {
		FromBlock string            `json:"fromBlock"`
		ToBlock   string            `json:"toBlock"`
		Address   json.RawMessage   `json:"address"`
		Topics    []json.RawMessage `json:"topics"`
	}
	if err := json.Unmarshal(raw, &filter); err != nil {
		return nil, &fakeRPCError{Code: -32602, Message: err.Error()}
	}
	from, okFrom := c.tag(filter.FromBlock)
	to, okTo := c.tag(filter.ToBlock)
	if !okFrom || !okTo || to < from {
		return nil, &fakeRPCError{Code: -32602, Message: "invalid block range"}
	}
	if c.logRange > 0 && to-from+1 > c.logRange {
		return nil, &fakeRPCError{Code: -32005, Message: fmt.Sprintf("block range is too large, max is %d", c.logRange)}
	}
	var addresses []common.Address
	if len(filter.Address) > 0 && json.Unmarshal(filter.Address, &addresses) != nil {
		var one common.Address
		if err := json.Unmarshal(filter.Address, &one); err != nil {
			return nil, &fakeRPCError{Code: -32602, Message: err.Error()}
		}
		addresses = []common.Address{one}
	}
	topics := make([][]common.Hash, len(filter.Topics))
	for i, position := range filter.Topics {
		if len(position) == 0 || string(position) == "null" {
			continue
		}
		if json.Unmarshal(position, &topics[i]) != nil {
			var one common.Hash
			if err := json.Unmarshal(position, &one); err != nil {
				return nil, &fakeRPCError{Code: -32602, Message: err.Error()}
			}
			topics[i] = []common.Hash{one}
		}
	}
	matched := []types.Log{}
	if c.hideLogs {
		return matched, nil
	}
	for _, log := range c.logs {
		if log.BlockNumber < from || log.BlockNumber > to ||
			(len(addresses) > 0 && !slices.Contains(addresses, log.Address)) {
			continue
		}
		matches := true
		for i, wanted := range topics {
			if len(wanted) > 0 && (i >= len(log.Topics) || !slices.Contains(wanted, log.Topics[i])) {
				matches = false
			}
		}
		if matches {
			log.BlockHash = c.header(log.BlockNumber).Hash()
			matched = append(matched, log)
		}
	}
	return matched, nil
}

func EVMAddressTopic(address string) string {
	return "0x" + strings.Repeat("0", 24) + strings.ToLower(address[2:])
}

func EVMUint256Word(value string) string {
	return "0x" + strings.Repeat("0", 64-len(value)) + strings.ToLower(value)
}
