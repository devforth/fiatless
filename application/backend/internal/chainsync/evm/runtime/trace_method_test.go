package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Serves exposed blocks raw, with receipts and a root-call trace from the methods it lists; others are missing.
type rawTraceNode struct {
	*fakeNode
	methods []string
}

func (n rawTraceNode) CallContext(_ context.Context, result any, method string, args ...any) error {
	if method == "eth_getCode" {
		return json.Unmarshal([]byte(`"0x"`), result)
	}
	if method != "eth_getBlockByNumber" && method != "eth_getBlockReceipts" && !slices.Contains(n.methods, method) {
		return missingMethod{method}
	}
	n.mu.Lock()
	var block *types.Block
	for _, candidate := range n.blocks {
		if hexutil.EncodeUint64(candidate.NumberU64()) == fmt.Sprint(args[0]) || candidate.Hash().Hex() == fmt.Sprint(args[0]) {
			block = candidate
		}
	}
	receipts := make([]*types.Receipt, 0)
	if block != nil {
		for _, transaction := range block.Transactions() {
			receipts = append(receipts, n.receipts[transaction.Hash()])
		}
	}
	n.mu.Unlock()
	if block == nil {
		return json.Unmarshal([]byte(`null`), result)
	}
	signer := types.LatestSignerForChainID(n.chainID)
	var answer any
	switch method {
	case "eth_getBlockReceipts":
		answer = receipts
	case "eth_getBlockByNumber":
		header, err := json.Marshal(block.Header())
		if err != nil {
			return err
		}
		var raw map[string]any
		if err := json.Unmarshal(header, &raw); err != nil {
			return err
		}
		transactions := make([]any, 0)
		for index, transaction := range block.Transactions() {
			from, err := types.Sender(signer, transaction)
			if err != nil {
				return err
			}
			// A node writes the signature too; a legacy transaction is read by its v.
			v, r, signature := transaction.RawSignatureValues()
			transactions = append(transactions, map[string]any{
				"hash": transaction.Hash(), "from": from, "to": transaction.To(), "value": (*hexutil.Big)(transaction.Value()),
				"input": hexutil.Bytes(transaction.Data()), "type": hexutil.Uint64(transaction.Type()),
				"gasPrice": (*hexutil.Big)(transaction.GasPrice()), "chainId": (*hexutil.Big)(transaction.ChainId()),
				"v": (*hexutil.Big)(v), "r": (*hexutil.Big)(r), "s": (*hexutil.Big)(signature),
				"blockHash": block.Hash(), "blockNumber": (*hexutil.Big)(block.Number()), "transactionIndex": hexutil.Uint64(index),
			})
		}
		raw["hash"], raw["transactions"], raw["uncles"] = block.Hash(), transactions, []any{}
		answer = raw
	default:
		traces := make([]any, 0)
		for index, transaction := range block.Transactions() {
			from, err := types.Sender(signer, transaction)
			if err != nil {
				return err
			}
			call := map[string]any{"from": from, "to": transaction.To(), "value": "0x0"}
			if method == "trace_block" {
				call["callType"] = "call"
				traces = append(traces, map[string]any{"type": "call", "action": call, "traceAddress": []int{},
					"transactionHash": transaction.Hash(), "transactionPosition": index})
				continue
			}
			call["type"] = "CALL"
			traces = append(traces, map[string]any{"txHash": transaction.Hash(), "result": call})
		}
		answer = traces
	}
	payload, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	return json.Unmarshal(payload, result)
}

// Grows the fake chain to head with empty blocks, each the child of the last.
func (n *fakeNode) extendTo(head uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for position := n.blockNumber + 1; position <= head; position++ {
		parent := n.headers[strconv.FormatUint(position-1, 10)]
		header := &types.Header{ParentHash: parent.Hash(), Number: new(big.Int).SetUint64(position),
			TxHash: types.EmptyTxsHash, GasLimit: parent.GasLimit, Time: parent.Time + 1,
			Extra: []byte(fmt.Sprintf("fiatless-runtime-test-%d", position))}
		n.headers[strconv.FormatUint(position, 10)] = header
		n.blocks[position] = types.NewBlockWithHeader(header)
	}
	n.blockNumber = head
}

func lastBlockTraceMethod(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) (int64, string) {
	t.Helper()
	var row struct {
		Position int64
		Method   *string
	}
	if err := db.Raw(`
		SELECT block.position, block.metadata->>? AS method
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN chain_blocks AS block ON block.id = checkpoint.last_block_id
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = ?`,
		chainevm.TraceMethodKey, blockchainID, chainevm.Stream).Scan(&row).Error; err != nil {
		t.Fatalf("read the checkpoint's last block: %v", err)
	}
	if row.Method == nil {
		return row.Position, ""
	}
	return row.Position, *row.Method
}

// Provisioned at 42 on a 50-block chain and read through 44; restart composes again as fiatless_runtime.
func traceMethodRuntime(t *testing.T, methods ...string) (
	fixture runtimeNetworkFixture, db *gorm.DB, restart func(methods ...string) error,
) {
	t.Helper()
	ctx := context.Background()
	db = testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture = seedRuntimeNetwork(t, db, blockchainID, 1)
	fixture.node.extendTo(50)
	runtimeDB, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pool, err := runtimeDB.DB(); err == nil {
			_ = pool.Close()
		}
	})
	config := testRuntimeConfig()
	config.Schedule.LiveDrainMaxSteps = 2
	run := func(db *gorm.DB, methods []string) error {
		network := fixture.network
		network.Node = rawTraceNode{fixture.node, methods}
		bundle, err := evmruntime.NewBundle(ctx, db, []evmruntime.Network{network}, config)
		if err != nil {
			t.Fatalf("compose with a node answering %v: %v", methods, err)
		}
		if err := bundle.Provision(ctx); err != nil {
			t.Fatalf("provision: %v", err)
		}
		return liveTaskOf(t, bundle, blockchainID).Do(ctx)
	}
	if err := run(db, methods); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if position, method := lastBlockTraceMethod(t, db, blockchainID); position != 44 || method != methods[0] {
		t.Fatalf("block %d records %q, want block 44 read with %s", position, method, methods[0])
	}
	return fixture, db, func(methods ...string) error { return run(runtimeDB, methods) }
}

// A restart keeps trace_block, the method the network's blocks were read with, though callTracer answers too.
func TestARestartedRuntimeKeepsTheTraceMethodItsBlocksWereReadWith(t *testing.T) {
	fixture, db, restart := traceMethodRuntime(t, "trace_block")
	if err := restart("debug_traceBlockByNumber", "trace_block"); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if position, method := lastBlockTraceMethod(t, db, fixture.network.BlockchainID); position != 46 || method != "trace_block" {
		t.Fatalf("after the restart block %d records %q, want block 46 read with trace_block", position, method)
	}
}

// The 12-confirmation policy decides: block 45 waits until the node counts 12 on block 44, then uses trace_block.
func TestARestartedRuntimeMovesToTheOtherTraceMethodOnceThePolicyConfirmsTheLastBlockRead(t *testing.T) {
	fixture, db, restart := traceMethodRuntime(t, "debug_traceBlockByNumber")
	blockchainID := fixture.network.BlockchainID
	transaction, receipt := erc20Transfer(t, 1, common.HexToAddress("0xdac17f958d2ee523a2206206994597c13d831ec7"),
		common.HexToAddress("0x2000000000000000000000000000000000000002"), big.NewInt(1))
	fixture.node.exposeTransferBlock(t, 45, transaction, receipt)
	fixture.node.extendTo(54) // block 44 has 11

	err := restart("trace_block")
	var named *scan.ReadFailure
	checkpoint := loadRuntimeCheckpoint(t, db, blockchainID)
	if !errors.As(err, &named) || named.Reason != chainevm.NodeTraceRefused || checkpoint.NextPosition != 45 ||
		checkpoint.LastError == nil || *checkpoint.LastError != chainevm.NodeTraceRefused {
		t.Fatalf("live task = %v, next %d, last error %v; want block 45 to wait as %s",
			err, checkpoint.NextPosition, checkpoint.LastError, chainevm.NodeTraceRefused)
	}

	fixture.node.extendTo(55) // block 44 has 12
	if err := restart("trace_block"); err != nil {
		t.Fatalf("once block 44 is confirmed: %v", err)
	}
	if position, method := lastBlockTraceMethod(t, db, blockchainID); position != 46 || method != "trace_block" {
		t.Fatalf("block %d records %q, want blocks 45 and 46 read with trace_block", position, method)
	}
}
