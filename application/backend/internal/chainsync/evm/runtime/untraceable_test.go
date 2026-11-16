package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	chainevm "fiatless/internal/chainsync/evm"
	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/models"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"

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
}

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
			return n.trace(ctx)
		}
		// Every other block, and the head the runtime probes, traces: no block but this one has a transaction.
		return json.Unmarshal([]byte(`[]`), result)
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
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1, models.ConfirmationPolicyModeCount)
	holder := seedRuntimeDepositWallet(t, db, blockchainID, fixture.assetID, "holder", 7,
		time.Now().UTC().Add(-time.Minute), 0)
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

// R25-SCALE-1: a trace the node streams past the run is the block's trace failing, named so its door accepts it,
// not a node too slow for every block.
func TestARunCutWhileTheNodeTracesNamesTheTraceFailed(t *testing.T) {
	bundle, node, blockchainID, db, _, _ := untraceableRuntime(t, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}, time.Second)
	live := liveTaskOf(t, bundle, blockchainID)
	err := runLiveTask(live)
	if !errors.Is(err, scan.ErrStepInterrupted) || node.traced.Load() == 0 ||
		!strings.Contains(err.Error(), "the trace of the next block on network eip155:1 did not finish inside the "+
			"live scanner's 1s run, and is asked again at the next cycle") ||
		!strings.Contains(err.Error(), `"A block its node cannot trace"`) {
		t.Fatalf("a trace slower than its run: %v", err)
	}
	if checkpoint := loadRuntimeCheckpoint(t, db, blockchainID); checkpoint.NextPosition != 34 ||
		checkpoint.LastError == nil || *checkpoint.LastError != chainevm.NodeTraceFailed {
		t.Fatalf("the cut run left next_position %d and last_error %v, want 34 and %s", checkpoint.NextPosition,
			checkpoint.LastError, chainevm.NodeTraceFailed)
	}
	// R26-SCALE-TRACE-OPERATOR: a trace the run cut twice in a row is not asked again until its pause ends.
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

// R26-SCALE-TRACE-OPERATOR: a node that failed the block's trace twice in a row is not asked again inside the pause,
// whose runs are heartbeats that keep the wait named.
func TestAFailedTraceWaitsOutItsPauseWithoutAskingTheNode(t *testing.T) {
	bundle, node, blockchainID, db, _, _ := untraceableRuntime(t, func(context.Context) error {
		return errors.New("execution timeout")
	}, 0)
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

// The pass fiatless evm-untraceable-pass leaves on the scanner's last block is read at the next run: the block commits
// with the transfers traced one transaction at a time, its own trace never asked again.
func TestThePassOnTheLastBlockCommitsTheBlockItPasses(t *testing.T) {
	executionTimeout := errors.New("execution timeout")
	bundle, node, blockchainID, db, block, holder := untraceableRuntime(t, func(context.Context) error {
		return executionTimeout
	}, 0)
	live := liveTaskOf(t, bundle, blockchainID)
	var named *scan.ReadFailure
	if err := runLiveTask(live); !errors.As(err, &named) || named.Reason != chainevm.NodeTraceFailed {
		t.Fatalf("an execution timeout on the block's trace: %v", err)
	}
	if checkpoint := loadRuntimeCheckpoint(t, db, blockchainID); checkpoint.NextPosition != 34 ||
		checkpoint.LastError == nil || *checkpoint.LastError != chainevm.NodeTraceFailed {
		t.Fatalf("checkpoint next %d, last error %v; want 34 waiting as %s", checkpoint.NextPosition,
			checkpoint.LastError, chainevm.NodeTraceFailed)
	}

	transaction := block.Transactions()[0]
	pass, err := json.Marshal(chainevm.UntraceablePass{
		BlockHash: block.Hash().Hex(), TraceMethod: "debug_traceBlockByNumber",
		Transactions: []chainevm.PassedTransaction{{Hash: transaction.Hash().Hex(), Transfers: []chainevm.InternalTransfer{{
			TracePath: "0", From: "0x6000000000000000000000000000000000000006", To: holder, ValueAtomic: "42",
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`
		UPDATE chain_blocks SET metadata = metadata || jsonb_build_object(?::text, ?::jsonb)
		 WHERE id = (SELECT last_block_id FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?)`,
		chainevm.UntraceablePassKey, string(pass), blockchainID, chainevm.Stream).Error; err != nil {
		t.Fatal(err)
	}
	traced := node.traced.Load()
	if err := runLiveTask(live); err != nil {
		t.Fatalf("the passed block: %v", err)
	}
	checkpoint := loadRuntimeCheckpoint(t, db, blockchainID)
	if checkpoint.NextPosition <= 34 || checkpoint.LastError != nil || node.traced.Load() != traced {
		t.Fatalf("checkpoint next %d, last error %v, traces %d (were %d); want the block committed untraced",
			checkpoint.NextPosition, checkpoint.LastError, node.traced.Load(), traced)
	}
	var credited int64
	if err := db.Raw(`
		SELECT count(*) FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE event.blockchain_id = ? AND event.event_key = ? AND lower(effect.address) = ? AND effect.raw_amount = '42'
		   AND event.block_hash = ?`,
		blockchainID, "evm:"+transaction.Hash().Hex()+":native:trace:0", holder, block.Hash().Hex()).
		Scan(&credited).Error; err != nil {
		t.Fatal(err)
	}
	var method string
	if err := db.Raw(`SELECT metadata->>? FROM chain_blocks WHERE blockchain_id = ? AND block_hash = ?`,
		chainevm.TraceMethodKey, blockchainID, block.Hash().Hex()).Scan(&method).Error; err != nil {
		t.Fatal(err)
	}
	if credited != 1 || method != "debug_traceBlockByNumber" {
		t.Fatalf("credits to the holder %d, block trace method %q; want the pass's transfer credited once", credited,
			method)
	}
}
