package evm

import (
	"context"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
)

// batchRPC is a node that carries several calls in one request. It answers
// the three head tags from the plain fake's headers and counts the single
// header calls the source makes beside the batch.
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

// The three tagged headers travel in one request when the node can carry a
// batch: one token of the client's limiter instead of three, one round trip
// instead of three queued in sequence. Behind a 10 RPS limiter the head read
// cost 30% of the scanner's budget every second it was behind.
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

// A tag the node does not know fails as one element of the batch, not as
// the batch: optional stays optional, required stays required, exactly as
// the single calls behave.
func TestABatchElementErrorDegradesLikeASingleCall(t *testing.T) {
	fixture, node := newBatchFixture(t)
	node.elemErrs["safe"] = errors.New("unknown block tag")

	optional, err := batchSource(t, fixture, node, RPCSourceConfig{}).Heads(context.Background())
	if err != nil || optional.Safe != nil || optional.Finalized == nil {
		t.Fatalf("optional safe tag in a batch: heads=%#v err=%v", optional, err)
	}
	// The node's own reason travels with a required tag's refusal; an element
	// error read as "no answer" would report an empty response instead.
	_, err = batchSource(t, fixture, node, RPCSourceConfig{RequireSafeTag: true}).Heads(context.Background())
	if err == nil || !strings.Contains(err.Error(), "safe EVM head") || !strings.Contains(err.Error(), "unknown block tag") {
		t.Fatalf("required safe tag in a batch: err = %v", err)
	}
	node.elemErrs = map[string]error{"latest": errors.New("node busy")}
	if _, err := batchSource(t, fixture, node, RPCSourceConfig{}).Heads(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "observed EVM head") || !strings.Contains(err.Error(), "node busy") {
		t.Fatalf("observed head element error: err = %v", err)
	}
}

// A node that refuses batches altogether answers the whole request; the
// source then reads the three headers one call at a time, as before.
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
