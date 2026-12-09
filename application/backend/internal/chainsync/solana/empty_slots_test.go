package solana

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/pkg/httpclient"

	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// fakeRPC, naming each call the source makes; a full read of a held slot waits until its channel closes.
type callsRPC struct {
	*fakeRPC
	mu    sync.Mutex
	calls []string
	hold  map[uint64]chan struct{}
}

func (r *callsRPC) note(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, call)
}

func (r *callsRPC) made() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func (r *callsRPC) GetBlocks(
	ctx context.Context, start uint64, end *uint64, commitment solanarpc.CommitmentType,
) (solanarpc.BlocksResult, error) {
	r.note(fmt.Sprint("list ", start))
	return r.fakeRPC.GetBlocks(ctx, start, end, commitment)
}

func (r *callsRPC) GetBlockWithOpts(
	ctx context.Context, slot uint64, opts *solanarpc.GetBlockOpts,
) (*solanarpc.GetBlockResult, error) {
	r.note(fmt.Sprint("header ", slot))
	return r.fakeRPC.GetBlockWithOpts(ctx, slot, opts)
}

func (r *callsRPC) RPCCallWithCallback(
	ctx context.Context, method string, params []any, callback func(*http.Request, *http.Response) error,
) error {
	slot := params[0].(uint64)
	r.note(fmt.Sprint("block ", slot))
	if held := r.hold[slot]; held != nil {
		<-held
	}
	return r.fakeRPC.RPCCallWithCallback(ctx, method, params, callback)
}

func noVisit(Observation) error { return nil }

// R30F-SOL-PACE: a skipped slot cost four getBlock calls (the refused read and the next block's header, again in the
// step after its prefetch), and each slot of a gap paid them anew. A finalized block's parent proves its whole gap
// once; a slot inside it is then answered with no call, a block or a header asked alike.
func TestAGapIsProvedOnceAndCostsNoFurtherCall(t *testing.T) {
	rpc := &callsRPC{fakeRPC: &fakeRPC{slot: 110, blocks: map[uint64]*solanarpc.GetBlockResult{
		100: testBlock(0x10, 0x0f), 104: testBlock(0x14, 0x10), 105: testBlock(0x15, 0x14),
	}}}
	source := testSource(t, rpc)
	ctx := context.Background()
	if _, err := source.Block(ctx, 101, noVisit); !errors.Is(err, ErrSlotSkipped) {
		t.Fatalf("slot 101 below block 104, whose parent is 100: %v, want ErrSlotSkipped", err)
	}
	if want := []string{"block 101", "list 101", "header 104"}; !slices.Equal(rpc.made(), want) {
		t.Fatalf("proving slot 101 empty made %v, want %v", rpc.made(), want)
	}
	for _, slot := range []uint64{101, 102, 103} {
		_, blockErr := source.Block(ctx, slot, noVisit)
		_, headerErr := source.Header(ctx, slot)
		if !errors.Is(blockErr, ErrSlotSkipped) || !errors.Is(headerErr, ErrSlotSkipped) {
			t.Fatalf("slot %d inside the proven gap: %v, %v; want ErrSlotSkipped", slot, blockErr, headerErr)
		}
	}
	if _, err := source.Block(ctx, 104, noVisit); err != nil {
		t.Fatalf("block 104: %v", err)
	}
	if want := []string{"block 101", "list 101", "header 104", "block 104"}; !slices.Equal(rpc.made(), want) {
		t.Fatalf("the gap's other slots made %v, want no call past %v", rpc.made(), want[:3])
	}

	// An omitted parentSlot decodes as 0 and proves nothing, however often it is read.
	rpc.parentSlot = map[uint64]uint64{104: 0}
	pruned := testSource(t, rpc)
	for range 2 {
		if _, err := pruned.Header(ctx, 102); errors.Is(err, ErrSlotSkipped) {
			t.Fatal("a block that names no parent slot proved slot 102 empty")
		}
	}
}

// The scanner reads the next block anyway: a slot the last getBlocks list skips waits for that block's read in flight
// and is proved by its parent, at no call of its own. A prefetch never reads such a slot; its step does.
func TestASlotTheListSkipsWaitsForTheNextBlocksRead(t *testing.T) {
	held := make(chan struct{})
	rpc := &callsRPC{fakeRPC: &fakeRPC{slot: 110, blocks: map[uint64]*solanarpc.GetBlockResult{
		96: testBlock(0x60, 0x5f), 98: testBlock(0x62, 0x60), 100: testBlock(0x64, 0x62),
		102: testBlock(0x66, 0x64), 103: testBlock(0x67, 0x66),
	}}, hold: map[uint64]chan struct{}{100: held}}
	source := testSource(t, rpc)
	ctx := context.Background()
	// Lists 98 to 103 from 97 on: 99 and 101 are skipped by the list, not yet proved empty.
	if _, err := source.Block(ctx, 97, noVisit); !errors.Is(err, ErrSlotSkipped) {
		t.Fatalf("slot 97: %v, want ErrSlotSkipped", err)
	}
	before := len(rpc.made())

	reading := make(chan error, 1)
	go func() {
		_, err := source.Block(ctx, 100, noVisit)
		reading <- err
	}()
	// Its read in flight, held by the node.
	for !slices.Contains(rpc.made(), "block 100") {
		time.Sleep(time.Millisecond)
	}
	waited := make(chan error, 1)
	go func() {
		_, err := source.Block(httpclient.WithBackgroundPriority(ctx), 99, noVisit)
		waited <- err
	}()
	// Time to read slot 99 itself, were it not waiting.
	time.Sleep(50 * time.Millisecond)
	close(held)
	if err := <-reading; err != nil {
		t.Fatalf("block 100: %v", err)
	}
	if err := <-waited; !errors.Is(err, ErrSlotSkipped) {
		t.Fatalf("slot 99 while block 100 was read: %v, want ErrSlotSkipped by its parent", err)
	}
	if made := rpc.made()[before:]; !slices.Equal(made, []string{"block 100"}) {
		t.Fatalf("slot 99 made %v, want block 100's read alone", made)
	}

	// Nothing reads block 102: the prefetch of 101 gives way to its step, which proves it.
	before = len(rpc.made())
	if _, err := source.Block(httpclient.WithBackgroundPriority(ctx), 101, noVisit); err == nil ||
		errors.Is(err, ErrSlotSkipped) || len(rpc.made()) != before {
		t.Fatalf("a prefetch of slot 101 = %v after %v, want a miss with no call", err, rpc.made()[before:])
	}
	if _, err := source.Block(ctx, 101, noVisit); !errors.Is(err, ErrSlotSkipped) {
		t.Fatalf("the step's read of slot 101: %v, want ErrSlotSkipped", err)
	}
}
