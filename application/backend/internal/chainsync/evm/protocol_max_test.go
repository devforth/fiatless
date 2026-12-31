package evm

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// Ethereum's 200M gas a block from Amsterdam on, EIP-7825's 2^24 a transaction; a value transfer to a warm account
// nets 6,800 gas.
const (
	blockGas    = 200_000_000
	txGas       = 1 << 24
	transferGas = 6_800
)

// A callTracer answer for txs transactions of calls value transfers each, every frame's input the caller's
// memory of inputBytes, written as a node streams it.
func tracerAnswer(txs, calls, inputBytes int) (io.Reader, blockRead, []*types.Receipt) {
	block := blockRead{transactions: make([]nodeTransaction, txs)}
	receipts := make([]*types.Receipt, txs)
	for index := range txs {
		block.transactions[index] = nodeTransaction{Hash: common.BytesToHash([]byte{byte(index >> 8), byte(index), 1})}
		receipts[index] = &types.Receipt{Status: types.ReceiptStatusSuccessful}
	}
	reader, writer := io.Pipe()
	go func() {
		input := "0x" + strings.Repeat("00", inputBytes)
		write := func(s string) bool { _, err := io.WriteString(writer, s); return err == nil }
		write("[")
		for index := range txs {
			if index > 0 {
				write(",")
			}
			write(fmt.Sprintf(`{"txHash":"%s","result":{"from":"0x%040x","to":"0x%040x","type":"CALL","value":"0x0",`+
				`"gas":"0x1000000","gasUsed":"0x1000000","input":"0x","calls":[`, block.transactions[index].Hash.Hex(), 1, 2))
			for call := range calls {
				if call > 0 {
					write(",")
				}
				if !write(fmt.Sprintf(`{"from":"0x%040x","to":"0x%040x","gas":"0x8fc","gasUsed":"0x0","type":"CALL","input":"`,
					2, 3+call)) || !write(input) || !write(`","value":"0x1"}`) {
					return
				}
			}
			write("]}}")
		}
		write("]")
		_ = writer.Close()
	}()
	return reader, block, receipts
}

func livePeak(read func()) uint64 {
	live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	// Twice: a pool, as the JSON encoder's, keeps a buffer through the first.
	runtime.GC()
	runtime.GC()
	metrics.Read(live)
	base := live[0].Value.Uint64()
	var peak atomic.Uint64
	stop, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				metrics.Read(live)
				peak.Store(max(peak.Load(), live[0].Value.Uint64()))
			}
		}
	}()
	read()
	close(stop)
	<-sampled
	return max(peak.Load(), base) - base
}

// The most value transfers a block allows, and the largest answer they can make: each frame's input repeats the
// caller's memory, which costs no gas, so the answer is not bounded by gas. Read a value at a time, the heap holds
// one input and the transfers. FIATLESS_EVM_PROTOCOL_MAX=1 serves the largest answer whole; by default 1/128.
func TestAProtocolMaximumTraceAnswerIsReadInBoundedMemory(t *testing.T) {
	// Memory of w words costs 3w + w²/512; w = sqrt(512G/3) leaves the most frames times input for G gas.
	const words = 53_509
	memoryGas := 3*words + words*words/512
	perTx := (txGas - memoryGas) / transferGas
	txs := blockGas / txGas
	inputBytes := words * 32
	scale := 128
	if os.Getenv("FIATLESS_EVM_PROTOCOL_MAX") == "1" {
		scale = 1
	}
	for _, shape := range []struct {
		name             string
		txs, calls, size int
	}{
		{"the most transfers", 1, blockGas / transferGas, 0},
		{"the largest answer", txs, perTx, inputBytes / scale},
	} {
		reader, block, receipts := tracerAnswer(shape.txs, shape.calls, shape.size)
		counted := &countingReader{reader: reader}
		var transfers [][]InternalTransfer
		var err error
		started := time.Now()
		grew := livePeak(func() {
			transfers, err = callTracerTransfers(httpclient.NewJSONStream(counted, traceValueBytes), block, receipts)
		})
		took := time.Since(started)
		kept := 0
		for _, moved := range transfers {
			kept += len(moved)
		}
		if err != nil || kept != shape.txs*shape.calls {
			t.Fatalf("%s: kept %d transfers of %d: %v", shape.name, kept, shape.txs*shape.calls, err)
		}
		rate := float64(counted.read.Load()) / took.Seconds() / (1 << 20)
		t.Logf("%s: %d transactions of %d transfers, %d MiB answered, read in %s (%.0f MiB/s), live heap +%d MiB",
			shape.name, shape.txs, shape.calls, counted.read.Load()>>20, took.Round(time.Millisecond), rate, grew>>20)
		// One input as a token, in the decoder's buffer, and the transfers kept.
		if limit := uint64(4*shape.size) + 64<<20; grew > limit {
			t.Errorf("%s: the live heap grew %d MiB, past %d MiB: more than one frame's input was held",
				shape.name, grew>>20, limit>>20)
		}
	}
}

// A block's body is held whole, as go-ethereum hands it over: 20 MB of calldata at EIP-7623's 10 gas a byte. Its
// receipts, 533,333 empty logs at 375 gas each at most, are read a log at a time, and a transfer after them is kept.
func TestAProtocolMaximumBlockIsReadWithoutHoldingItsLogs(t *testing.T) {
	fixture := newRPCSourceFixture(t)
	rpc := &streamingFakeRPC{rawFakeRPC: rawFixtureRPC(t, fixture)}
	var block map[string]any
	if err := json.Unmarshal(rpc.results["eth_getBlockByNumber 0x32"], &block); err != nil {
		t.Fatal(err)
	}
	block["transactions"].([]any)[0].(map[string]any)["input"] = "0x" + strings.Repeat("00", blockGas/10)
	rpc.set(t, "eth_getBlockByNumber 0x32", block)
	receipt, transfer := *fixture.receipt, *fixture.receipt.Logs[0]
	receipt.Logs = make([]*types.Log, blockGas/375, blockGas/375+1)
	for index := range receipt.Logs {
		receipt.Logs[index] = &types.Log{Address: common.HexToAddress("0x3000000000000000000000000000000000000003"),
			Topics: []common.Hash{}, Data: []byte{}, BlockNumber: 50, TxHash: receipt.TxHash, BlockHash: receipt.BlockHash,
			Index: uint(index)}
	}
	transfer.Index = uint(len(receipt.Logs))
	receipt.Logs = append(receipt.Logs, &transfer)
	rpc.set(t, "eth_getBlockReceipts "+fixture.block.Hash().Hex(), []*types.Receipt{&receipt})
	receipt.Logs = nil
	answered := len(rpc.results["eth_getBlockByNumber 0x32"])
	logs := len(rpc.results["eth_getBlockReceipts "+fixture.block.Hash().Hex()])
	source := sourceWith(t, rpc, fixture.chainID, nil)

	var kept []LogObservation
	started := time.Now()
	grew := livePeak(func() {
		envelope, err := source.Block(t.Context(), 50)
		if err != nil {
			t.Fatal(err)
		}
		kept = envelope.Observations[0].Logs
	})
	if len(kept) != 1 || kept[0].LogIndex != blockGas/375 {
		t.Fatalf("kept %d logs, want the transfer after %d empty ones", len(kept), blockGas/375)
	}
	t.Logf("%d MiB of block and %d MiB of logs: read in %s, live heap +%d MiB", answered>>20, logs>>20,
		time.Since(started).Round(time.Millisecond), grew>>20)
	if grew > uint64(4*answered) {
		t.Errorf("the live heap grew %d MiB: the %d MiB of logs were held", grew>>20, logs>>20)
	}
}

type countingReader struct {
	reader io.Reader
	read   atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	c.read.Add(int64(n))
	return n, err
}
