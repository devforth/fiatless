package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

const (
	drainChainID       = 8453
	drainTokenContract = "0x1111111111111111111111111111111111111111"
	drainGasPrice      = 2
	drainNativeGas     = 21_000
	drainTokenGas      = 65_000
)

// The node a draining scanner reads: real headers, a balance history, and the sends it accepted.
type drainWorld struct {
	mu        sync.Mutex
	headers   map[int64]*types.Header
	positions map[common.Hash]int64
	anchor    common.Hash
	head      int64
	deltas    []drainDelta
	inbox     map[int64][]*types.Transaction
	landed    map[common.Hash]int64
	nonces    map[common.Address]uint64
	sent      []*types.Transaction
	sendCalls int
	refused   []error
	// Headers above it belong to a sibling chain: the same transactions under other hashes.
	forkedAbove int64
	// Each runs once, at the next call of its kind: the moment a lane is between its gate and its own locked check.
	hooks map[string]func()
	// The token's answer to a transfer it is asked to simulate, as under its issuer's blacklist or pause.
	tokenRefusal func(ethereum.CallMsg) error
	// What a transfer the treasury sends returns, when set: a token's own answer, which need not be true.
	treasuryAnswer []byte
	// Every transfer simulated, and the block it was asked at.
	simulated []drainCall
	// The next sends it takes whose answer is lost, as a timeout leaves them.
	lostAnswers int
	// eth_chainId calls answered.
	chainIDCalls int
	// Every block an account's nonce was asked at.
	nonceReads []gethrpc.BlockNumberOrHash
}

type drainCall struct {
	call ethereum.CallMsg
	hash common.Hash
}

func (w *drainWorld) refuseTransfers(refuse func(ethereum.CallMsg) error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tokenRefusal = refuse
}

func (w *drainWorld) Simulated() []drainCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]drainCall(nil), w.simulated...)
}

// The issuer refuses everything this address sends, as USDT's and USDC's blacklists do.
func refusedSender(sender string, refusal error) func(ethereum.CallMsg) error {
	return func(call ethereum.CallMsg) error {
		if call.From == common.HexToAddress(sender) {
			return refusal
		}
		return nil
	}
}

const (
	drainBalanceRead = "balance read"
	drainGasEstimate = "gas estimate"
	drainNonceRead   = "nonce read"
)

func (w *drainWorld) fire(kind string) {
	w.mu.Lock()
	hook := w.hooks[kind]
	delete(w.hooks, kind)
	w.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (w *drainWorld) OnNext(kind string, hook func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.hooks == nil {
		w.hooks = map[string]func(){}
	}
	w.hooks[kind] = hook
}

type drainDelta struct {
	position int64
	holder   common.Address
	token    bool
	amount   *big.Int
}

func newDrainWorld(anchor common.Hash) *drainWorld {
	return &drainWorld{
		headers: map[int64]*types.Header{}, positions: map[common.Hash]int64{}, anchor: anchor,
		inbox: map[int64][]*types.Transaction{}, landed: map[common.Hash]int64{},
		nonces: map[common.Address]uint64{},
	}
}

// Position 0 is the fixture's anchor block; the world's own chain starts above it, each block timed when it is made.
func (w *drainWorld) header(position int64) *types.Header {
	if header, ok := w.headers[position]; ok {
		return header
	}
	parent := w.anchor
	if position > 1 {
		parent = w.header(position - 1).Hash()
	}
	extra := []byte("fiatless-drain")
	if w.forkedAbove > 0 && position > w.forkedAbove {
		extra = []byte("fiatless-drain-fork")
	}
	header := &types.Header{
		ParentHash: parent, Number: big.NewInt(position), GasLimit: 30_000_000,
		Time: uint64(time.Now().Unix()), Extra: extra,
	}
	w.headers[position] = header
	w.positions[header.Hash()] = position
	return header
}

// Replaces every block above position with a sibling: the scanner sees a reorg, the node keeps its transactions.
func (w *drainWorld) fork(above int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.forkedAbove = above
	for position := range w.headers {
		if position > above {
			delete(w.headers, position)
		}
	}
}

func (w *drainWorld) SendCalls() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sendCalls
}

func (w *drainWorld) Header(position int64) *types.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.header(position)
}

func (w *drainWorld) advanceHead(to int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for w.head < to {
		w.head++
		w.header(w.head)
	}
}

func (w *drainWorld) Head() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.head
}

func (w *drainWorld) credit(position int64, holder string, token bool, amount *big.Int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deltas = append(w.deltas, drainDelta{
		position: position, holder: common.HexToAddress(holder), token: token, amount: new(big.Int).Set(amount),
	})
}

// The sends the node put in this block, in the order it accepted them.
func (w *drainWorld) takeBlock(position int64) []*types.Transaction {
	w.mu.Lock()
	defer w.mu.Unlock()
	included := w.inbox[position]
	delete(w.inbox, position)
	for _, transaction := range included {
		w.landed[transaction.Hash()] = position
	}
	return included
}

func (w *drainWorld) Sent() []*types.Transaction {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]*types.Transaction(nil), w.sent...)
}

func (w *drainWorld) Refused() []error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]error(nil), w.refused...)
}

func (w *drainWorld) NonceReads() []gethrpc.BlockNumberOrHash {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]gethrpc.BlockNumberOrHash(nil), w.nonceReads...)
}

func (w *drainWorld) balanceAt(holder common.Address, token bool, position int64) *big.Int {
	balance := new(big.Int)
	for _, delta := range w.deltas {
		if delta.position <= position && delta.holder == holder && delta.token == token {
			balance.Add(balance, delta.amount)
		}
	}
	return balance
}

func (w *drainWorld) positionOf(hash common.Hash) (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	position, ok := w.positions[hash]
	if !ok || position > w.head {
		return 0, fmt.Errorf("the drain world has no canonical block %s", hash)
	}
	return position, nil
}

func (w *drainWorld) ChainID(context.Context) (*big.Int, error) {
	w.mu.Lock()
	w.chainIDCalls++
	w.mu.Unlock()
	return big.NewInt(drainChainID), nil
}

func (w *drainWorld) BalanceAtCanonicalHash(_ context.Context, account common.Address, hash common.Hash) (*big.Int, error) {
	w.fire(drainBalanceRead)
	position, err := w.positionOf(hash)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.balanceAt(account, false, position), nil
}

func (w *drainWorld) ERC20BalanceAtCanonicalHash(
	_ context.Context, account, contract common.Address, hash common.Hash,
) (*big.Int, error) {
	if contract != common.HexToAddress(drainTokenContract) {
		return nil, fmt.Errorf("the drain world knows no token %s", contract)
	}
	w.fire(drainBalanceRead)
	w.fire("token " + drainBalanceRead + " of " + strings.ToLower(account.Hex()))
	position, err := w.positionOf(hash)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.balanceAt(account, true, position), nil
}

func (w *drainWorld) CanonicalHeaderAtHash(_ context.Context, hash common.Hash, expected int64) (int64, *big.Int, error) {
	position, err := w.positionOf(hash)
	if err != nil {
		return 0, nil, err
	}
	if position != expected {
		return 0, nil, fmt.Errorf("block %s is at %d, not %d", hash, position, expected)
	}
	return position, nil, nil
}

func (w *drainWorld) CodeAtCanonicalHash(context.Context, common.Address, common.Hash) ([]byte, error) {
	return []byte{}, nil
}

// A token transfer that succeeds answers true.
func (w *drainWorld) CallAtCanonicalHash(_ context.Context, call ethereum.CallMsg, hash common.Hash) ([]byte, error) {
	w.mu.Lock()
	w.simulated = append(w.simulated, drainCall{call: call, hash: hash})
	refuse, treasuryAnswer := w.tokenRefusal, w.treasuryAnswer
	w.mu.Unlock()
	if refuse != nil {
		if err := refuse(call); err != nil {
			return nil, err
		}
	}
	if treasuryAnswer != nil && call.From == common.HexToAddress(sweepTreasuryAddress) {
		return treasuryAnswer, nil
	}
	result := make([]byte, 32)
	result[31] = 1
	return result, nil
}

func (w *drainWorld) EstimateGasAtCanonicalHash(_ context.Context, call ethereum.CallMsg, _ common.Hash) (uint64, error) {
	w.fire(drainGasEstimate)
	// Keyed by the sender too, so a test can stop one wallet's plan.
	w.fire(drainGasEstimate + " from " + strings.ToLower(call.From.Hex()))
	return w.EstimateGas(context.Background(), call)
}

func (w *drainWorld) EstimateGas(_ context.Context, call ethereum.CallMsg) (uint64, error) {
	if len(call.Data) > 0 {
		return drainTokenGas, nil
	}
	return drainNativeGas, nil
}

func (w *drainWorld) SuggestGasPrice(context.Context) (*big.Int, error) {
	return big.NewInt(drainGasPrice), nil
}

func (w *drainWorld) SuggestGasTipCap(context.Context) (*big.Int, error) {
	return big.NewInt(drainGasPrice), nil
}

func (w *drainWorld) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if number == nil {
		return types.CopyHeader(w.header(w.head)), nil
	}
	if !number.IsInt64() || number.Int64() < 1 || number.Int64() > w.head {
		return nil, ethereum.NotFound
	}
	return types.CopyHeader(w.header(number.Int64())), nil
}

func (w *drainWorld) PendingNonceAt(_ context.Context, account common.Address) (uint64, error) {
	w.fire(drainNonceRead)
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.nonces[account], nil
}

func (w *drainWorld) TransactionByHash(_ context.Context, hash common.Hash) (*types.Transaction, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, transaction := range w.sent {
		if transaction.Hash() == hash {
			_, mined := w.landed[hash]
			return transaction, !mined, nil
		}
	}
	return nil, false, ethereum.NotFound
}

// The next block takes each send; a nonce out of order is refused as a node would.
func (w *drainWorld) SendRawTransaction(_ context.Context, wire []byte) (common.Hash, error) {
	var transaction types.Transaction
	if err := transaction.UnmarshalBinary(wire); err != nil {
		return common.Hash{}, err
	}
	sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(drainChainID)), &transaction)
	if err != nil {
		return common.Hash{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sendCalls++
	for _, known := range w.sent {
		if known.Hash() == transaction.Hash() {
			return transaction.Hash(), nil
		}
	}
	if transaction.Nonce() != w.nonces[sender] {
		// As geth words it.
		order := "too low"
		if transaction.Nonce() > w.nonces[sender] {
			order = "too high"
		}
		err := fmt.Errorf("nonce %s: address %s, tx: %d state: %d", order, sender, transaction.Nonce(), w.nonces[sender])
		w.refused = append(w.refused, err)
		return common.Hash{}, &drainRPCError{message: err.Error()}
	}
	w.nonces[sender]++
	w.sent = append(w.sent, &transaction)
	block := w.head + 1
	w.inbox[block] = append(w.inbox[block], &transaction)
	if w.lostAnswers > 0 {
		w.lostAnswers--
		return common.Hash{}, context.DeadlineExceeded
	}
	return transaction.Hash(), nil
}

// Only eth_getTransactionCount at a block hash: the nonce a sender had used by then.
func (w *drainWorld) CallContext(_ context.Context, result any, method string, args ...any) error {
	if method != "eth_getTransactionCount" || len(args) != 2 {
		return fmt.Errorf("the drain world does not answer %s", method)
	}
	account, ok := args[0].(common.Address)
	selector, okSelector := args[1].(gethrpc.BlockNumberOrHash)
	w.mu.Lock()
	w.nonceReads = append(w.nonceReads, selector)
	w.mu.Unlock()
	if !ok || !okSelector || selector.BlockHash == nil {
		return errors.New("the nonce was not read at a block hash")
	}
	position, err := w.positionOf(*selector.BlockHash)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	nonce := hexutil.Uint64(0)
	for _, transaction := range w.sent {
		at, mined := w.landed[transaction.Hash()]
		sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(drainChainID)), transaction)
		if mined && at <= position && err == nil && sender == account {
			nonce++
		}
	}
	*(result.(**hexutil.Uint64)) = &nonce
	return nil
}

type drainRPCError struct{ message string }

func (e *drainRPCError) Error() string  { return e.message }
func (e *drainRPCError) ErrorCode() int { return -32000 }

func drainAddress(value string) string { return strings.ToLower(common.HexToAddress(value).Hex()) }
