package tron

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/jsonrpc"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"google.golang.org/protobuf/proto"
)

// An info is kept without what no reader reads, which an outsider's contract makes megabytes: its return data, its
// message and its internal calls that move no TRX. The kept info serves the observation the node's own does, its TRX
// leg at its own index.
func TestAKeptInfoServesTheNodesObservationWithoutWhatNoReaderReads(t *testing.T) {
	info := successInfo(0x31, 266_000)
	info.ContractResult, info.ResMessage = [][]byte{make([]byte, 192<<10)}, []byte("REVERT opcode executed")
	info.InternalTransactions = []*core.InternalTransaction{
		internalLeg(router, 0x77, false, &core.InternalTransaction_CallValueInfo{}),
		internalLeg(router, 0x77, true, trx(5)),
		internalLeg(router, 0x77, false, trc10(9)),
		internalLeg(router, customer, false, trx(5_000_000)),
	}
	rpc := &cuttingRanges{left: math.MaxInt, asked: map[string]int{}, fakeRanges: &fakeRanges{reserved: map[string]bool{},
		fakeTronRPC: &fakeTronRPC{blocks: map[int64]*api.BlockExtention{7: testBlock(7, 7, 6,
			contractCall(t, 0x31, customer, router, 0, true))}, infos: map[int64][]*core.TransactionInfo{7: {info}}}}}
	source := cheapSource(t, rpc, customer)
	var observed []Observation
	for range 2 {
		envelope, err := source.History().Block(context.Background(), 7)
		if err != nil || len(envelope.Observations) != 1 {
			t.Fatalf("block 7 = %d observations, %v", len(envelope.Observations), err)
		}
		observed = append(observed, envelope.Observations[0])
	}
	if asked := rpc.asked[hex.EncodeToString(rawHash(0x31))]; asked != 1 {
		t.Fatalf("the info asked %d times, want once and then kept", asked)
	}
	legs := observed[1].InternalTransfers
	if !reflect.DeepEqual(observed[0], observed[1]) || len(legs) != 1 || legs[0].Index != 3 ||
		legs[0].To != base58Of(t, customer) || legs[0].ValueSun != "5000000" {
		t.Fatalf("read %+v, then from the kept info %+v; want the TRX leg to the customer at index 3 both times",
			observed[0].InternalTransfers, legs)
	}
	if kept := source.infos[hex.EncodeToString(rawHash(7))].bytes; kept > 1<<10 {
		t.Fatalf("the info kept weighs %d bytes, want it without its 192 KiB of return data", kept)
	}
}

// An internal call that moves TRX is kept whole, whatever it carries: a negative value is refused on every read.
func TestAKeptInfoRefusesANegativeLegAsTheNodesDoes(t *testing.T) {
	info := successInfo(0x31, 0)
	info.InternalTransactions = []*core.InternalTransaction{internalLeg(router, customer, false, trx(-1))}
	rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{blocks: map[int64]*api.BlockExtention{
		7: testBlock(7, 7, 6, contractCall(t, 0x31, customer, router, 0, true))},
		infos: map[int64][]*core.TransactionInfo{7: {info}}}}
	source := cheapSource(t, rpc, customer)
	for read := range 2 {
		if _, err := source.History().Block(context.Background(), 7); err == nil || !strings.Contains(err.Error(), "negative") {
			t.Fatalf("read %d of a negative internal leg = %v", read+1, err)
		}
	}
	if len(source.infos) != 1 {
		t.Fatalf("%d blocks' infos kept, want the second read to have reused block 7's", len(source.infos))
	}
}

// A node may answer an info of a million empty logs in 2 MB, which decoded holds some sixty times its size: kept, an
// info holds no more than it weighs against the cap.
func TestAKeptInfoHoldsWhatItWeighs(t *testing.T) {
	source := cheapSource(t, &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{}})
	empty := &core.TransactionInfo{Id: rawHash(0x31), Log: make([]*core.TransactionInfo_Log, 200_000)}
	for index := range empty.Log {
		empty.Log[index] = &core.TransactionInfo_Log{}
	}
	wire, err := proto.Marshal(empty)
	if err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for block := range 4 {
		// Decoded, as the client hands an answer over.
		info := &core.TransactionInfo{}
		if err := proto.Unmarshal(wire, info); err != nil {
			t.Fatal(err)
		}
		source.keepInfo(fmt.Sprintf("%064x", block), hex.EncodeToString(info.Id), info)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	held := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	weighed := 0
	for _, kept := range source.infos {
		weighed += kept.bytes
	}
	t.Logf("4 infos of %d bytes each kept: %d bytes weighed, %d bytes of heap held", len(wire), weighed, held)
	if len(source.infos) != 4 || held > int64(weighed)+4<<20 {
		t.Fatalf("%d infos kept, weighing %d bytes and holding %d bytes of heap: want all 4, holding what they weigh",
			len(source.infos), weighed, held)
	}
	runtime.KeepAlive(source)
}

// Two blocks of one height are stamped apart, and java-tron stamps each info with its block's time: an info stamped by
// another block at the height is that block's execution, refused as from another fork, never kept.
func TestAnInfoStampedByAnotherBlockAtItsHeightIsRefused(t *testing.T) {
	ours := testBlock(7, 0x7a, 6, transferTransaction(t, 0x31, payer, customer, 5_000_000))
	theirs := successInfo(0x31, 1_100_000)
	theirs.Result, theirs.BlockTimeStamp = core.TransactionInfo_FAILED, ours.BlockHeader.RawData.Timestamp+3_000
	own := successInfo(0x31, 266_000)
	own.BlockTimeStamp = ours.BlockHeader.RawData.Timestamp
	cheap := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{7: ours}, infos: map[int64][]*core.TransactionInfo{7: {theirs}}}}
	full := &fakeTronRPC{blocks: map[int64]*api.BlockExtention{7: ours}, infos: map[int64][]*core.TransactionInfo{7: {theirs}}}
	for name, read := range map[string]struct {
		node  *fakeTronRPC
		block func() ([]Observation, error)
	}{
		"a cheap read": {cheap.fakeTronRPC, func() ([]Observation, error) {
			envelope, err := cheapSource(t, cheap, customer).History().Block(context.Background(), 7)
			return envelope.Observations, err
		}},
		"a full read": {full, func() ([]Observation, error) {
			envelope, err := newTestSource(t, full).Block(context.Background(), 7)
			return envelope.Observations, err
		}},
	} {
		read.node.infos[7] = []*core.TransactionInfo{theirs}
		if _, err := read.block(); err == nil || !strings.Contains(err.Error(), "another fork") {
			t.Fatalf("%s of the other block's info = %v", name, err)
		}
		for _, info := range []*core.TransactionInfo{own, successInfo(0x31, 266_000)} {
			read.node.infos[7] = []*core.TransactionInfo{info}
			observations, err := read.block()
			if err != nil || len(observations) != 1 || !observations[0].Succeeded || observations[0].FeeSun != "266000" {
				t.Fatalf("%s of block 7's own info stamped %d = %+v, %v", name, info.BlockTimeStamp, observations, err)
			}
		}
	}
}

// Only a cut keeps the blocks a read finished: a range refused in a later block, as one whose logs answer stopped
// short, keeps none of them, which may lack a transfer that answer left out.
func TestARangeRefusedPastItsFirstBlockKeepsNoneOfIt(t *testing.T) {
	routed, routedLog := tokenPayment(0x31, 7, 7)
	direct, directLog := tokenPayment(0x32, 8, 8)
	rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{
			7: testBlock(7, 7, 6, contractCall(t, 0x31, payer, router, 0, true)),
			8: testBlock(8, 8, 7, contractCall(t, 0x32, payer, listedToken, 0, true)),
		},
		infos: map[int64][]*core.TransactionInfo{7: {routed}, 8: {direct}},
	}}
	// A pool's logs node behind answers none, and another of its nodes holds block 8.
	logs := &javaTronLogs{head: 8}
	source := logsSource(t, rpc, logs, 8)
	if _, err := source.Block(context.Background(), 7); refusedAs(err) != NodeLogsBehind {
		t.Fatalf("the range whose logs answer stopped short = %v, want %s from block 8", err, NodeLogsBehind)
	}
	logs.held = []jsonrpc.Log{routedLog, directLog}
	if envelope, err := source.Block(context.Background(), 7); err != nil || !creditsCustomer(t, envelope) {
		t.Fatalf("block 7 read again = %v, want the routed deposit the first logs answer left out", err)
	}
}

// Answers an info, then ends the read's time, as a deadline passing while the answer is on its way back.
type lateRanges struct {
	*fakeRanges
	end context.CancelFunc
}

func (r *lateRanges) GetTransactionInfoByID(ctx context.Context, id []byte) (*core.TransactionInfo, error) {
	defer r.end()
	return r.fakeRanges.GetTransactionInfoByID(ctx, id)
}

// A cut keeps the blocks it finished only up to the last its logs answer reaches: past that, a later block's direct
// transfer may show the answer stopped short, as block 8's shows of block 7's routed deposit here. A refusal keeps none.
func TestACutRangeKeepsOnlyTheBlocksItsLogsAnswerReaches(t *testing.T) {
	routed, routedLog := tokenPayment(0x31, 7, 7)
	direct, directLog := tokenPayment(0x32, 8, 8)
	for _, cut := range []struct {
		name    string
		reached []jsonrpc.Log
		left    int
		late    bool
		ranges  int
	}{
		{"in block 8's info, the answer short of block 7", nil, 0, false, 2},
		{"as block 8's refusal lands, the answer short of block 7", nil, 0, true, 2},
		{"in block 8's info, the answer reaching block 7", []jsonrpc.Log{routedLog}, 1, false, 1},
		{"none: refused in block 8, the answer reaching block 7", []jsonrpc.Log{routedLog}, math.MaxInt, false, 2},
	} {
		t.Run(cut.name, func(t *testing.T) {
			ranges := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{
				blocks: map[int64]*api.BlockExtention{
					7: testBlock(7, 7, 6, contractCall(t, 0x31, payer, router, 0, true)),
					8: testBlock(8, 8, 7, contractCall(t, 0x32, payer, listedToken, 0, true)),
				},
				infos: map[int64][]*core.TransactionInfo{7: {routed}, 8: {direct}},
			}}
			ctx, end := context.WithCancel(context.Background())
			defer end()
			cutter := &cuttingRanges{fakeRanges: ranges, left: cut.left, asked: map[string]int{}}
			var rpc interface {
				RPC
				RangeRPC
			} = cutter
			if cut.late {
				rpc = &lateRanges{fakeRanges: ranges, end: end}
			}
			// A pool's logs node behind answers what it reached, and another of its nodes holds block 8.
			logs := &javaTronLogs{head: 8, held: cut.reached}
			source := logsSource(t, rpc, logs, 8)
			if _, err := source.Block(ctx, 7); !errors.Is(err, context.DeadlineExceeded) && refusedAs(err) != NodeLogsBehind {
				t.Fatalf("the first read = %v, want it cut or refused as %s", err, NodeLogsBehind)
			}
			logs.held, cutter.left = []jsonrpc.Log{routedLog, directLog}, math.MaxInt
			if envelope, err := source.Block(context.Background(), 7); err != nil || !creditsCustomer(t, envelope) {
				t.Fatalf("block 7 after the cut = %v, want its routed deposit", err)
			}
			if len(ranges.asked) != cut.ranges {
				t.Fatalf("ranges asked %v, want %d: a cut serves only the blocks its answer reached, a refusal none",
					ranges.asked, cut.ranges)
			}
		})
	}
}
