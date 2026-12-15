package evm

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

type batchRPC struct {
	*fakeRPC
	batchCalls  atomic.Int32
	singleCalls atomic.Int32
	batchErr    error
	elemErrs    map[string]error
}

func (b *batchRPC) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	b.singleCalls.Add(1)
	return b.fakeRPC.HeaderByNumber(ctx, number)
}

func (b *batchRPC) BatchCallContext(_ context.Context, elems []gethrpc.BatchElem) error {
	b.batchCalls.Add(1)
	if b.batchErr != nil {
		return b.batchErr
	}
	for i := range elems {
		if elems[i].Method != "eth_getBlockByNumber" || len(elems[i].Args) != 2 || elems[i].Args[1] != false {
			return errors.New("unexpected batch element: " + elems[i].Method)
		}
		tag, _ := elems[i].Args[0].(string)
		key := map[string]string{
			"latest": strconv.FormatUint(b.blockNumber, 10), "safe": "-4", "finalized": "-3",
		}[tag]
		if err := b.elemErrs[tag]; err != nil {
			elems[i].Error = err
			continue
		}
		target, ok := elems[i].Result.(**types.Header)
		if !ok {
			return errors.New("batch element result is not a header pointer")
		}
		*target = b.headers[key]
	}
	return nil
}

func newBatchFixture(t *testing.T) (rpcSourceFixture, *batchRPC) {
	t.Helper()
	fixture := newRPCSourceFixture(t)
	node := &batchRPC{fakeRPC: fixture.rpc, elemErrs: map[string]error{}}
	return fixture, node
}

func batchSource(t *testing.T, fixture rpcSourceFixture, node *batchRPC, config RPCSourceConfig) *RPCSource {
	t.Helper()
	config.ChainID = fixture.chainID
	source, err := NewRPCSource(node, config)
	if err != nil {
		t.Fatal(err)
	}
	return source
}

func TestTheThreeHeadTagsTravelAsOneBatch(t *testing.T) {
	fixture, node := newBatchFixture(t)
	heads, err := batchSource(t, fixture, node, RPCSourceConfig{}).Heads(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if heads.Observed.Position != 50 || heads.Safe == nil || heads.Safe.Position != 49 ||
		heads.Finalized == nil || heads.Finalized.Position != 48 {
		t.Fatalf("batched heads = %#v", heads)
	}
	if node.batchCalls.Load() != 1 || node.singleCalls.Load() != 0 {
		t.Fatalf("head read made %d batch and %d single calls, want 1 and 0",
			node.batchCalls.Load(), node.singleCalls.Load())
	}
}

func TestABatchElementErrorDegradesLikeASingleCall(t *testing.T) {
	fixture, node := newBatchFixture(t)
	node.elemErrs["safe"] = errors.New("unknown block tag")

	optional, err := batchSource(t, fixture, node, RPCSourceConfig{}).Heads(context.Background())
	if err != nil || optional.Safe != nil || optional.Finalized == nil {
		t.Fatalf("optional safe tag in a batch: heads=%#v err=%v", optional, err)
	}
	node.elemErrs = map[string]error{"latest": errors.New("node busy")}
	if _, err := batchSource(t, fixture, node, RPCSourceConfig{}).Heads(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "observed EVM head") || !strings.Contains(err.Error(), "node busy") {
		t.Fatalf("observed head element error: err = %v", err)
	}
}

func TestABatchTheNodeRefusesFallsBackToSingleCalls(t *testing.T) {
	fixture, node := newBatchFixture(t)
	node.batchErr = errors.New("batch requests are not supported")

	heads, err := batchSource(t, fixture, node, RPCSourceConfig{}).Heads(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if heads.Observed.Position != 50 || heads.Safe == nil || heads.Safe.Position != 49 ||
		heads.Finalized == nil || heads.Finalized.Position != 48 {
		t.Fatalf("fallback heads = %#v", heads)
	}
	if node.batchCalls.Load() != 1 || node.singleCalls.Load() != 3 {
		t.Fatalf("fallback made %d batch and %d single calls, want 1 and 3",
			node.batchCalls.Load(), node.singleCalls.Load())
	}
}

// A load-balanced pool answers each tag from its own backend: a tag ahead of the head it trails is left out of that
// read, never clamped onto a block the node did not name, and the read goes on.
func TestATagAheadOfTheHeadItTrailsIsLeftOutOfTheRead(t *testing.T) {
	at := func(position int64) *types.Header {
		return &types.Header{ParentHash: common.HexToHash("0x44"), Number: big.NewInt(position), GasLimit: 30_000_000}
	}
	for _, c := range []struct {
		name                    string
		safe, finalized         int64
		wantSafe, wantFinalized uint64
		safeKept, finalizedKept bool
	}{
		{name: "finalized above latest", safe: 49, finalized: 60, wantSafe: 49, safeKept: true},
		{name: "safe above latest", safe: 55, finalized: 48, wantFinalized: 48, finalizedKept: true},
		{name: "both above latest", safe: 61, finalized: 60},
		{name: "finalized above safe", safe: 47, finalized: 48, wantFinalized: 48, finalizedKept: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fixture, node := newBatchFixture(t)
			fixture.rpc.headers["-4"], fixture.rpc.headers["-3"] = at(c.safe), at(c.finalized)
			heads, err := batchSource(t, fixture, node, RPCSourceConfig{}).Heads(context.Background())
			if err != nil {
				t.Fatalf("the read failed: %v", err)
			}
			if heads.Observed.Position != 50 || (heads.Safe != nil) != c.safeKept ||
				(heads.Finalized != nil) != c.finalizedKept ||
				(c.safeKept && heads.Safe.Position != c.wantSafe) ||
				(c.finalizedKept && heads.Finalized.Position != c.wantFinalized) {
				t.Fatalf("heads = latest %d, safe %+v, finalized %+v", heads.Observed.Position, heads.Safe,
					heads.Finalized)
			}
		})
	}
}

// Order is all the read forgives: a tag whose position cannot be a block's still fails it.
func TestATagWhosePositionCannotBeABlocksStillFailsTheRead(t *testing.T) {
	fixture, node := newBatchFixture(t)
	fixture.rpc.headers["-3"] = &types.Header{Number: new(big.Int).Lsh(big.NewInt(1), 64)}
	if _, err := batchSource(t, fixture, node, RPCSourceConfig{}).Heads(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "finalized EVM head: invalid position") {
		t.Fatalf("a finalized tag past the uint64 range: err = %v", err)
	}
}

func TestTagsOutOfOrderAreLoggedAtMostOnceAMinute(t *testing.T) {
	fixture, node := newBatchFixture(t)
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	var logs bytes.Buffer
	source := batchSource(t, fixture, node, RPCSourceConfig{
		Clock: func() time.Time { return now }, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	read := func(after time.Duration) {
		t.Helper()
		now = now.Add(after)
		if _, err := source.Heads(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	read(0)
	if logs.Len() != 0 {
		t.Fatalf("tags in order were logged: %s", logs.String())
	}
	fixture.rpc.headers["-3"] = &types.Header{ParentHash: common.HexToHash("0x55"), Number: big.NewInt(60)}
	for _, after := range []time.Duration{time.Second, 30 * time.Second, 29 * time.Second, time.Second} {
		read(after)
	}
	if lines := strings.Count(logs.String(), "level=WARN"); lines != 2 {
		t.Fatalf("over 61 s of reads out of order, %d lines were logged, want 2:\n%s", lines, logs.String())
	}
	if !strings.Contains(logs.String(), "latest=50 safe=49 finalized=60") {
		t.Fatalf("the line does not name the answers:\n%s", logs.String())
	}
}
