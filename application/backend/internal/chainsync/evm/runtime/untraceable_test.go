package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Serves blocks as raw JSON-RPC, so the scanner traces them; the trace of one block is whatever trace answers.
type untraceableNode struct {
	*fakeNode
	untraceable uint64
	trace       func(ctx context.Context) error
	traced      atomic.Int64
	// The whole block's trace, in place of trace.
	whole func(result any) error
	// debug_traceTransaction's answer; nil: the node has no such method.
	alone func(ctx context.Context, hash string) (any, error)
}

// The node's own answer that a trace failed, as geth spells its tracer's timeout.
type tracerTimeout struct{}

func (tracerTimeout) Error() string  { return "execution timeout" }
func (tracerTimeout) ErrorCode() int { return -32000 }

func (n *untraceableNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	position := func() uint64 {
		text, _ := args[0].(string)
		number, _ := hexutil.DecodeUint64(text)
		return number
	}
	switch method {
	case "eth_getCode":
		return json.Unmarshal([]byte(`"0x"`), result)
	case "eth_getBlockReceipts":
		n.mu.Lock()
		receipts := []*types.Receipt{}
		for _, block := range n.blocks {
			if block.Hash().Hex() == fmt.Sprint(args[0]) {
				for _, transaction := range block.Transactions() {
					receipts = append(receipts, n.receipts[transaction.Hash()])
				}
			}
		}
		n.mu.Unlock()
		encoded, err := json.Marshal(receipts)
		if err != nil {
			return err
		}
		return json.Unmarshal(encoded, result)
	case "eth_getBlockByNumber":
		block, err := n.fakeNode.BlockByNumber(ctx, new(big.Int).SetUint64(position()))
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(block.Header())
		if err != nil {
			return err
		}
		var answer map[string]any
		if err := json.Unmarshal(encoded, &answer); err != nil {
			return err
		}
		answer["uncles"] = []any{}
		transactions := []any{}
		for index, transaction := range block.Transactions() {
			encoded, err := transaction.MarshalJSON()
			if err != nil {
				return err
			}
			var fields map[string]any
			if err := json.Unmarshal(encoded, &fields); err != nil {
				return err
			}
			from, err := types.Sender(types.LatestSignerForChainID(n.fakeNode.chainID), transaction)
			if err != nil {
				return err
			}
			fields["from"], fields["blockHash"] = from, block.Hash()
			fields["blockNumber"], fields["transactionIndex"] = hexutil.Uint64(block.NumberU64()), hexutil.Uint64(index)
			transactions = append(transactions, fields)
		}
		answer["transactions"] = transactions
		encoded, err = json.Marshal(answer)
		if err != nil {
			return err
		}
		return json.Unmarshal(encoded, result)
	case "debug_traceBlockByNumber":
		if position() == n.untraceable {
			n.traced.Add(1)
			if n.whole != nil {
				return n.whole(result)
			}
			return n.trace(ctx)
		}
		// Every other block, and the head the runtime probes, traces: no block but this one has a transaction.
		return json.Unmarshal([]byte(`[]`), result)
	case "debug_traceCall":
		return json.Unmarshal([]byte(`{"type":"CALL","from":"0x0000000000000000000000000000000000000000"}`), result)
	case "debug_traceTransaction":
		if n.alone == nil {
			break
		}
		answer, err := n.alone(ctx, fmt.Sprint(args[0]))
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(answer)
		if err != nil {
			return err
		}
		return json.Unmarshal(encoded, result)
	}
	return missingMethod{method}
}

// One transaction to a contract at the scanner's next block, whose trace the node never gives.
func untraceableRuntime(
	t *testing.T, trace func(context.Context) error, drain time.Duration,
) (*evmruntime.Bundle, *untraceableNode, uuid.UUID, *gorm.DB, *types.Block, string) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1)
	holder := seedRuntimeDepositWallet(t, db, blockchainID, "holder", 7,
		time.Now().UTC().Add(-time.Minute))
	var address string
	if err := db.Raw(`SELECT address FROM deposit_wallets WHERE id = ?`, holder).Scan(&address).Error; err != nil {
		t.Fatal(err)
	}
	node := &untraceableNode{fakeNode: fixture.node, untraceable: 34, trace: trace}
	network := fixture.network
	network.Node = node
	config := testRuntimeConfig()
	config.Schedule.ScannerDrainTimeout = drain
	bundle, err := evmruntime.NewBundle(context.Background(), db, []evmruntime.Network{network}, config)
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	// The block's transactions are traced alone from the head at 40.
	rotateCountPolicy(t, db, blockchainID, 2, 7)
	for position := uint64(35); position <= fixture.node.blockNumber; position++ {
		fixture.node.exposeEmptyBlock(position)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	contract := common.HexToAddress("0x6000000000000000000000000000000000000006")
	transaction, err := types.SignNewTx(key, types.LatestSignerForChainID(big.NewInt(1)), &types.LegacyTx{
		To: &contract, Value: new(big.Int), Gas: 16_000_000, GasPrice: big.NewInt(1_000_000_000),
	})
	if err != nil {
		t.Fatal(err)
	}
	receipt := &types.Receipt{Type: types.LegacyTxType, Status: types.ReceiptStatusSuccessful, GasUsed: 16_000_000,
		CumulativeGasUsed: 16_000_000, EffectiveGasPrice: big.NewInt(1_000_000_000), TxHash: transaction.Hash(),
		Logs: []*types.Log{}}
	block := fixture.node.exposeTransferBlock(t, 34, transaction, receipt)
	return bundle, node, blockchainID, db, block, strings.ToLower(address)
}

// A trace the node streams past the run is the block's trace failing, named so its door accepts it,
// not a node too slow for every block.
func TestARunCutWhileTheNodeTracesNamesTheTraceFailed(t *testing.T) {
	bundle, node, blockchainID, db, _, _ := untraceableRuntime(t, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}, time.Second)
	// Not deep enough yet to trace its transactions alone.
	rotateCountPolicy(t, db, blockchainID, 3, 20)
	live := liveTaskOf(t, bundle, blockchainID)
	err := runLiveTask(live)
	if !errors.Is(err, scan.ErrStepInterrupted) || node.traced.Load() == 0 ||
		!strings.Contains(err.Error(), "the trace of the next block on network eip155:1 did not finish inside the "+
			"live scanner's 1s run, and is asked again at the next cycle") ||
		!strings.Contains(err.Error(), "connect/evm-nodes#untraceable-block") {
		t.Fatalf("a trace slower than its run: %v", err)
	}
	if checkpoint := loadRuntimeCheckpoint(t, db, blockchainID); checkpoint.NextPosition != 34 ||
		checkpoint.LastError == nil || *checkpoint.LastError != chainevm.NodeTraceFailed {
		t.Fatalf("the cut run left next_position %d and last_error %v, want 34 and %s", checkpoint.NextPosition,
			checkpoint.LastError, chainevm.NodeTraceFailed)
	}
	// A trace the run cut twice in a row is not asked again until its pause ends.
	traced := node.traced.Load()
	if err := runLiveTask(live); !errors.Is(err, scan.ErrStepInterrupted) || node.traced.Load() != traced+1 ||
		!strings.Contains(err.Error(), "and is asked again from ") {
		t.Fatalf("the run after a cut trace: %v, %d traces (were %d); want it asked again and paused", err,
			node.traced.Load(), traced)
	}
	if err := runLiveTask(live); !errors.Is(err, tasks.ErrBackingOff) || node.traced.Load() != traced+1 {
		t.Fatalf("the run after two cut traces: %v, %d traces (were %d); want the node not asked", err,
			node.traced.Load(), traced+1)
	}
}

// A node that failed the block's trace twice in a row is not asked again inside the pause,
// whose runs are heartbeats that keep the wait named.
func TestAFailedTraceWaitsOutItsPauseWithoutAskingTheNode(t *testing.T) {
	bundle, node, blockchainID, db, _, _ := untraceableRuntime(t, func(context.Context) error {
		return errors.New("execution timeout")
	}, 0)
	rotateCountPolicy(t, db, blockchainID, 3, 20)
	live := liveTaskOf(t, bundle, blockchainID)
	for try, again := range []string{"at the next cycle", "from "} {
		err := runLiveTask(live)
		var named *scan.ReadFailure
		if !errors.As(err, &named) || named.Reason != chainevm.NodeTraceFailed || errors.Is(err, tasks.ErrBackingOff) ||
			!strings.Contains(err.Error(), "the trace of the next block on network eip155:1 failed, and is asked "+
				"again "+again) || node.traced.Load() != int64(try)+1 {
			t.Fatalf("try %d: %v, %d traces; want the failure named with its next try", try+1, err, node.traced.Load())
		}
	}
	for run := 1; run <= 3; run++ {
		err := runLiveTask(live)
		if !errors.Is(err, tasks.ErrBackingOff) || !strings.Contains(err.Error(), "execution timeout") ||
			node.traced.Load() != 2 {
			t.Fatalf("run %d inside the pause: %v, %d traces; want a heartbeat naming the last answer, the node "+
				"not asked", run, err, node.traced.Load())
		}
		if checkpoint := loadRuntimeCheckpoint(t, db, blockchainID); checkpoint.NextPosition != 34 ||
			checkpoint.LastError == nil || *checkpoint.LastError != chainevm.NodeTraceFailed {
			t.Fatalf("run %d left next_position %d and last_error %v, want the wait at 34 still named %s", run,
				checkpoint.NextPosition, checkpoint.LastError, chainevm.NodeTraceFailed)
		}
	}
}

func contractCall(t *testing.T, gas uint64, to common.Address, value int64, data []byte) (*types.Transaction, *types.Receipt) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := types.SignNewTx(key, types.LatestSignerForChainID(big.NewInt(1)), &types.LegacyTx{
		To: &to, Value: big.NewInt(value), Gas: gas, GasPrice: big.NewInt(1_000_000_000), Data: data,
	})
	if err != nil {
		t.Fatal(err)
	}
	return transaction, &types.Receipt{Type: types.LegacyTxType, Status: types.ReceiptStatusSuccessful, GasUsed: gas,
		CumulativeGasUsed: gas, EffectiveGasPrice: big.NewInt(1_000_000_000), TxHash: transaction.Hash(), Logs: []*types.Log{}}
}

func pays(to, value string) map[string]any {
	const sender, contract = "0x5000000000000000000000000000000000000005", "0x6000000000000000000000000000000000000006"
	return map[string]any{"type": "CALL", "from": sender, "to": contract, "value": "0x0", "calls": []any{
		map[string]any{"type": "CALL", "from": contract, "to": to, "value": value}}}
}

// The canonical credits of an amount to the address, by the key's suffix and the block's hash.
func creditsOf(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, eventKey, address, amount string, block common.Hash) int64 {
	t.Helper()
	var credited int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE event.blockchain_id = ? AND event.event_key = ? AND lower(effect.address) = ? AND effect.raw_amount = ?
		   AND event.block_hash = ? AND event.status = 'canonical'`,
		blockchainID, eventKey, address, amount, block.Hex()).Scan(&credited).Error; err != nil {
		t.Fatal(err)
	}
	return credited
}

// The live task goes on by itself past a transaction no node traces: after the second failure it traces the block's
// transactions one by one, three rounds with a pause between two, and only that one's internal transfers are missing.
func TestTheLiveTaskReadsABlockWithAnUntraceableTransactionByItself(t *testing.T) {
	bundle, node, blockchainID, db, _, holder := untraceableRuntime(t, func(context.Context) error {
		return tracerTimeout{}
	}, 0)
	payment, paymentReceipt := contractCall(t, 50_000, common.HexToAddress("0x6000000000000000000000000000000000000006"), 0,
		[]byte{1})
	// It sends the holder 5 wei itself, and what its calls moved is what no node can say.
	loop, loopReceipt := contractCall(t, 16_000_000, common.HexToAddress(holder), 5, nil)
	block := node.exposeBlock(t, 34, []*types.Transaction{loop, payment}, []*types.Receipt{loopReceipt, paymentReceipt})
	var asked []string
	node.alone = func(_ context.Context, hash string) (any, error) {
		asked = append(asked, hash)
		if hash == payment.Hash().Hex() {
			return pays(holder, "0x2a"), nil
		}
		return nil, tracerTimeout{}
	}
	live := liveTaskOf(t, bundle, blockchainID)
	// Two failed traces of the block, then the ends of the first two rounds, which are no failures.
	for run, says := range []string{"asked again at the next cycle", "asked again from ", "1 fail and are asked again from ",
		"1 fail and are asked again from "} {
		err := runLiveTask(live)
		if err == nil || !strings.Contains(err.Error(), says) || errors.Is(err, tasks.ErrBackingOff) != (run > 1) {
			t.Fatalf("run %d: %v; want %q", run+1, err, says)
		}
		if checkpoint := loadRuntimeCheckpoint(t, db, blockchainID); checkpoint.NextPosition != 34 ||
			checkpoint.LastError == nil || *checkpoint.LastError != chainevm.NodeTraceFailed {
			t.Fatalf("run %d left next_position %d and last_error %v", run+1, checkpoint.NextPosition, checkpoint.LastError)
		}
		if run > 1 {
			evmruntime.PassTracePause(time.Minute)
		}
	}
	if err := runLiveTask(live); err != nil {
		t.Fatalf("the run of the third round: %v", err)
	}
	if checkpoint := loadRuntimeCheckpoint(t, db, blockchainID); checkpoint.NextPosition != 42 || checkpoint.LastError != nil {
		t.Fatalf("next_position %d, last_error %v; want the scanner at the head", checkpoint.NextPosition, checkpoint.LastError)
	}
	failing := loop.Hash().Hex()
	asked = slices.Compact(asked)
	if want := []string{payment.Hash().Hex(), failing}; node.traced.Load() != 2 || !slices.Equal(asked, want) {
		t.Fatalf("%d traces of the block, then %v; want 2, then %v", node.traced.Load(), asked, want)
	}
	if got := creditsOf(t, db, blockchainID, "evm:"+payment.Hash().Hex()+":native:trace:0", holder, "42", block.Hash()); got != 1 {
		t.Fatalf("%d credits of the other transaction's internal transfer, want 1", got)
	}
	if got := creditsOf(t, db, blockchainID, "evm:"+loop.Hash().Hex()+":native:root", holder, "5", block.Hash()); got != 1 {
		t.Fatalf("%d credits of the untraced transaction's own transfer, want 1", got)
	}
	// The audit log holds a block's list once, however often it is read again, and another list of the block beside it.
	recorded := func(block string) (events []string) {
		t.Helper()
		if err := db.Raw(`
			SELECT event.actor_type || ' ' || event.metadata::text FROM audit_events AS event
			  JOIN chain_sync_checkpoints AS checkpoint ON checkpoint.id::text = event.target_id
			 WHERE event.action = 'chain_sync_checkpoint.pass_untraceable' AND event.target_type = 'chain_sync_checkpoint'
			   AND checkpoint.blockchain_id = ? AND checkpoint.stream = ? AND event.metadata->>'block' = ?`,
			blockchainID, chainevm.Stream, block).Scan(&events).Error; err != nil {
			t.Fatal(err)
		}
		return events
	}
	want := fmt.Sprintf(`worker {"block": %q, "position": 34, "transactions": [%q]}`, block.Hash().Hex(), failing)
	if events := recorded(block.Hash().Hex()); !slices.Equal(events, []string{want}) {
		t.Fatalf("the audit log holds %q, want %q", events, want)
	}
	for try, list := range [][]string{{failing}, {"0xa", failing}, {"0xa", failing}} {
		if err := evmruntime.RecordUntraced(context.Background(), db, blockchainID, "again", 34, block.Hash().Hex(), list); err != nil {
			t.Fatal(err)
		}
		if events := recorded(block.Hash().Hex()); len(events) != min(try, 1)+1 {
			t.Fatalf("after another reading without %v the audit log holds %q", list, events)
		}
	}
}

// A payment the block's trace gave once stays when a reorg takes the block and brings it back and no node traces it any
// more: the scanner reads what it stored, and does not halt.
func TestAPaymentStaysWhenItsBlockComesBackAndNoLongerTraces(t *testing.T) {
	for name, forked := range map[string]bool{
		"the fork holds nothing": false, "in the fork it moved another sum": true,
	} {
		t.Run(name, func(t *testing.T) {
			bundle, node, blockchainID, db, _, holder := untraceableRuntime(t, nil, 0)
			payment, receipt := contractCall(t, 50_000, common.HexToAddress("0x6000000000000000000000000000000000000006"), 0,
				[]byte{1})
			other, otherReceipt := contractCall(t, 21_000, common.HexToAddress("0x6000000000000000000000000000000000000006"), 0, nil)
			for position := uint64(26); position < 34; position++ {
				node.exposeEmptyBlock(position)
			}
			// Both reorgs stay within the deepest the scanner follows.
			node.mu.Lock()
			node.blockNumber = 38
			node.mu.Unlock()
			block := node.exposeTransferBlock(t, 34, payment, receipt)
			sum, traces := "0x2a", true
			node.whole = func(result any) error {
				if !traces {
					return tracerTimeout{}
				}
				listed := []any{map[string]any{"txHash": payment.Hash(), "result": pays(holder, sum)},
					map[string]any{"txHash": other.Hash(), "result": pays(holder, "0x0")}}
				node.mu.Lock()
				listed = listed[:len(node.blocks[34].Transactions())]
				node.mu.Unlock()
				encoded, err := json.Marshal(listed)
				if err != nil {
					return err
				}
				return json.Unmarshal(encoded, result)
			}
			node.alone = func(context.Context, string) (any, error) { return nil, tracerTimeout{} }
			live := liveTaskOf(t, bundle, blockchainID)
			runTo := func(next int64) {
				t.Helper()
				var err error
				for range 30 {
					if err = runLiveTask(live); loadRuntimeCheckpoint(t, db, blockchainID).NextPosition == next && err == nil {
						return
					}
					evmruntime.PassTracePause(chainevm.TraceRetryCeiling)
				}
				t.Fatalf("the scanner is at %d after 30 runs, want %d: %v",
					loadRuntimeCheckpoint(t, db, blockchainID).NextPosition, next, err)
			}
			credited := func(amount string, in *types.Block) int64 {
				t.Helper()
				return creditsOf(t, db, blockchainID, "evm:"+payment.Hash().Hex()+":native:trace:0", holder, amount, in.Hash())
			}
			runTo(39)
			if got := credited("42", block); got != 1 {
				t.Fatalf("%d credits before the reorg, want 1", got)
			}

			back := node.snapshot()
			if forked {
				again := *receipt
				sum = "0x2b"
				fork := node.exposeBlock(t, 34, []*types.Transaction{payment, other}, []*types.Receipt{&again, otherReceipt})
				node.extendTo(39)
				runTo(40)
				if got := credited("43", fork); got != 1 {
					t.Fatalf("%d credits of the fork's sum, want 1", got)
				}
			} else {
				node.exposeBlock(t, 34, nil, nil)
				node.extendTo(39)
				runTo(40)
			}
			if got := credited("42", block); got != 0 {
				t.Fatalf("%d credits while the block is off the chain", got)
			}

			traces = false
			back()
			node.extendTo(40)
			runTo(41)
			if got := credited("42", block); got != 1 {
				t.Fatalf("%d credits once the block is back, want the stored one", got)
			}
			if checkpoint := loadRuntimeCheckpoint(t, db, blockchainID); checkpoint.HaltedAt != nil || checkpoint.LastError != nil {
				t.Fatalf("the scanner halted at %v, last error %v", checkpoint.HaltedAt, checkpoint.LastError)
			}
			// Nothing is missing, so nothing is recorded as missing.
			var recorded int64
			if err := db.Raw(`SELECT count(*) FROM audit_events WHERE action = 'chain_sync_checkpoint.pass_untraceable'`).
				Scan(&recorded).Error; err != nil || recorded != 0 {
				t.Fatalf("%d events of a block read whole (%v)", recorded, err)
			}
		})
	}
}

// The function returned puts the chain back as it is now.
func (n *fakeNode) snapshot() func() {
	n.mu.Lock()
	defer n.mu.Unlock()
	headers, blocks, receipts, head := maps.Clone(n.headers), maps.Clone(n.blocks), maps.Clone(n.receipts), n.blockNumber
	return func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		n.headers, n.blocks, n.receipts, n.blockNumber = headers, blocks, receipts, head
	}
}

// Blocks first to last each hold one transaction, which the node holds a while and then fails.
type untraceableRunNode struct {
	*untraceableNode
	first, last uint64
	mu          sync.Mutex
	asks        map[string]int
	inFlight    atomic.Int64
	peak        atomic.Int64
}

func (n *untraceableRunNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	var text string
	if method == "debug_traceBlockByNumber" {
		position, _ := hexutil.DecodeUint64(args[0].(string))
		if position < n.first || position > n.last {
			return n.untraceableNode.CallContext(ctx, result, method, args...)
		}
		text = strconv.FormatUint(position, 10)
	} else if method == "debug_traceTransaction" {
		text = args[0].(common.Hash).Hex()
	} else {
		return n.untraceableNode.CallContext(ctx, result, method, args...)
	}
	n.mu.Lock()
	n.asks[text]++
	n.mu.Unlock()
	now := n.inFlight.Add(1)
	defer n.inFlight.Add(-1)
	for seen := n.peak.Load(); now > seen && !n.peak.CompareAndSwap(seen, now); seen = n.peak.Load() {
	}
	hold := 5 * time.Millisecond
	if method == "debug_traceBlockByNumber" {
		hold = 50 * time.Millisecond
	}
	select {
	case <-time.After(hold):
		return tracerTimeout{}
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Nine blocks in a row each hold nothing but a transaction no node traces, as an outsider fills a quiet network. The
// scanner passes them all by itself, across a restart, and never asks the node for two traces at once: such a block's
// trace may take it down.
func TestARunOfUntraceableBlocksIsReadByItselfAndNeverTracedTogether(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1)
	node := &untraceableRunNode{untraceableNode: &untraceableNode{fakeNode: fixture.node}, first: 34, last: 42,
		asks: map[string]int{}}
	network := fixture.network
	network.Node = node
	rotateCountPolicy(t, db, blockchainID, 2, 5)
	config := testRuntimeConfig()
	config.Schedule.LiveDrainMaxSteps = 2
	compose := func() tasks.Task {
		bundle, err := evmruntime.NewBundle(context.Background(), db, []evmruntime.Network{network}, config)
		if err != nil {
			t.Fatalf("compose: %v", err)
		}
		if err := bundle.Provision(context.Background()); err != nil {
			t.Fatalf("provision: %v", err)
		}
		return liveTaskOf(t, bundle, blockchainID)
	}
	live := compose()
	fixture.node.extendTo(node.last + 8)
	// The first composition asked the trace of its head.
	want := map[string]int{"41": 1}
	var loops []string
	for position := node.first; position <= node.last+8; position++ {
		if position > node.last {
			fixture.node.exposeEmptyBlock(position)
			continue
		}
		loop, receipt := contractCall(t, 16_000_000, common.HexToAddress("0x6000000000000000000000000000000000000006"), 0, nil)
		fixture.node.exposeBlock(t, position, []*types.Transaction{loop}, []*types.Receipt{receipt})
		// Every one of them whole twice, then its transaction in three rounds.
		want[strconv.FormatUint(position, 10)] += 2
		loops = append(loops, loop.Hash().Hex())
	}
	next := func() uint64 { return uint64(loadRuntimeCheckpoint(t, db, blockchainID).NextPosition) }
	for runs, restarted := 1, false; next() <= node.last; runs++ {
		err := runLiveTask(live)
		if runs > 60 {
			t.Fatalf("block %d still waits after %d runs: %v", next(), runs, err)
		}
		if !restarted && next() > node.first {
			// The process that read 34 asked 35 whole once, which the new one does not remember.
			live, restarted = compose(), true
			want["35"]++
		}
		evmruntime.PassTracePause(chainevm.TraceRetryCeiling)
	}
	// A prefetch the last run started would be counted by now.
	time.Sleep(200 * time.Millisecond)
	node.mu.Lock()
	defer node.mu.Unlock()
	for _, loop := range loops {
		if node.asks[loop] < 3 {
			t.Fatalf("transaction %s was asked %d times", loop, node.asks[loop])
		}
		delete(node.asks, loop)
	}
	if !maps.Equal(node.asks, want) || node.peak.Load() != 1 {
		t.Fatalf("trace asks %v, at most %d at once; want %v, one at a time", node.asks, node.peak.Load(), want)
	}
}
