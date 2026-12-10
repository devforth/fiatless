package tron

import (
	"context"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/client/credits"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/client/jsonrpc"
	api "github.com/devforth/fiatless/application/backend/pkg/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/pkg/proto/tron/core"

	"google.golang.org/protobuf/proto"
)

type fakeRanges struct {
	*fakeTronRPC
	reserved map[string]bool
	asked    [][2]int64
}

func (r *fakeRanges) GetBlockRange(_ context.Context, from, to int64) ([]*api.BlockExtention, error) {
	r.asked = append(r.asked, [2]int64{from, to})
	var blocks []*api.BlockExtention
	for number := from; number < to; number++ {
		if block, ok := r.blocks[number]; ok {
			blocks = append(blocks, block)
		}
	}
	return blocks, nil
}

func (r *fakeRanges) GetTransactionInfoByID(ctx context.Context, id []byte) (*core.TransactionInfo, error) {
	r.reserved[hex.EncodeToString(id)] = credits.Reserved(ctx)
	for number, infos := range r.infos {
		for _, info := range infos {
			if string(info.GetId()) == string(id) {
				placed := proto.Clone(info).(*core.TransactionInfo)
				placed.BlockNumber = number
				return placed, nil
			}
		}
	}
	return &core.TransactionInfo{}, nil
}

type noLogs struct{}

func (noLogs) Head(context.Context) (uint64, error) { return math.MaxInt64, nil }

func (noLogs) Logs(context.Context, uint64, uint64, []string, string) ([]jsonrpc.Log, error) {
	return nil, nil
}

func cheapSource(t *testing.T, rpc *fakeRanges, watched ...byte) *RPCSource {
	t.Helper()
	addresses := map[string]struct{}{}
	for _, seed := range watched {
		address, err := NormalizeAddress(hex.EncodeToString(rawAddress(seed)))
		if err != nil {
			t.Fatal(err)
		}
		addresses[address] = struct{}{}
	}
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	source, err := NewRPCSource(rpc, RPCSourceConfig{Clock: func() time.Time { return now }, Cheap: &CheapReads{
		Cheap: func() bool { return true }, Ranges: rpc, Logs: noLogs{}, LogsSetting: "TRON_NODE_HTTP_URL",
		Watched: func(context.Context) (Watched, error) { return Watched{Addresses: addresses}, nil },
	}})
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// A transaction the treasury sent settles a payout: its info draws on the payouts' reserve, a deposit's never does.
func TestCheapReadsOfOurOwnSendsDrawOnTheReserve(t *testing.T) {
	rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{7: testBlock(7, 7, 6,
			transferTransaction(t, 0x31, 0x11, 0x22, 1_000_000), transferTransaction(t, 0x32, 0x33, 0x11, 2_000_000),
			transferTransaction(t, 0x34, 0x44, 0x55, 3_000_000))},
		infos: map[int64][]*core.TransactionInfo{7: {successInfo(0x31, 0), successInfo(0x32, 0), successInfo(0x34, 0)}},
	}}
	envelope, err := cheapSource(t, rpc, 0x11).History().Block(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(envelope.Observations) != 2 {
		t.Fatalf("observations = %d, want the send and the deposit of the watched address", len(envelope.Observations))
	}
	sent, deposit := hex.EncodeToString(rawHash(0x31)), hex.EncodeToString(rawHash(0x32))
	if len(rpc.reserved) != 2 || !rpc.reserved[sent] || rpc.reserved[deposit] {
		t.Fatalf("infos read %v: want the send's on the reserve and the deposit's not", rpc.reserved)
	}
	if len(rpc.asked) != 1 || rpc.asked[0] != [2]int64{7, 8} {
		t.Fatalf("a history read asked ranges %v, want its block alone", rpc.asked)
	}
}

func TestACheapRangeIsOneChainInOrder(t *testing.T) {
	// Keyed by the answer's place: a node that skips a block, or answers another chain's.
	for name, test := range map[string]struct {
		blocks map[int64]*api.BlockExtention
		want   string
	}{
		"a skipped block": {map[int64]*api.BlockExtention{7: testBlock(7, 7, 6), 8: testBlock(9, 9, 8)},
			"returned block 9 for position 8"},
		"another parent": {map[int64]*api.BlockExtention{7: testBlock(7, 7, 6), 8: testBlock(8, 8, 0x66)},
			"blocks 7 and 8 of one range are on different chains"},
	} {
		rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{blocks: test.blocks}}
		source := cheapSource(t, rpc)
		source.heads = scan.Heads{Observed: scan.Head{Position: 8}}
		if _, err := source.Block(context.Background(), 7); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s read as %v, want %q", name, err, test.want)
		}
	}
}

// A range reaching past int64 is refused before the node is asked: its block numbers would wrap.
func TestACheapRangePastInt64IsNeverAsked(t *testing.T) {
	rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{}}
	_, err := cheapSource(t, rpc).History().Block(context.Background(), math.MaxInt64)
	if err == nil || !strings.Contains(err.Error(), "exceed the node range") || len(rpc.asked) != 0 {
		t.Fatalf("block 2^63-1 read as %v, after asking the node for %v", err, rpc.asked)
	}
}

// An info the node places in another block than the range read lists its transaction in comes from another fork.
func TestAnInfoFromAnotherBlockIsRefused(t *testing.T) {
	rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{7: testBlock(7, 7, 6, transferTransaction(t, 0x31, 0x11, 0x22, 1))},
		infos:  map[int64][]*core.TransactionInfo{9: {successInfo(0x31, 0)}},
	}}
	_, err := cheapSource(t, rpc, 0x22).History().Block(context.Background(), 7)
	if err == nil || !strings.Contains(err.Error(), "another fork") {
		t.Fatalf("an info from block 9 for block 7 read as %v", err)
	}
	// One the node never executed is an info it does not keep, named at the head.
	rpc.infos = map[int64][]*core.TransactionInfo{}
	source := cheapSource(t, rpc, 0x22)
	source.heads = scan.Heads{Observed: scan.Head{Position: 7}}
	var failure *scan.ReadFailure
	if _, err := source.Block(context.Background(), 7); !errors.As(err, &failure) || failure.Reason != NodeInfosUnkept {
		t.Fatalf("a missing info at the head read as %v", err)
	}
}

// Cheap mode asks the head once a range; full mode at every step, as before.
func TestCheapReadsAskTheHeadOnceARange(t *testing.T) {
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	cheap := true
	rpc := &fakeTronRPC{now: testBlock(7, 7, 6)}
	asked := 0
	counting := &countingRPC{fakeTronRPC: rpc, asked: &asked}
	source, err := NewRPCSource(counting, RPCSourceConfig{Clock: func() time.Time { return now }, Cheap: &CheapReads{
		Cheap: func() bool { return cheap }, Ranges: &fakeRanges{fakeTronRPC: rpc},
		Watched: func(context.Context) (Watched, error) { return Watched{}, nil },
	}})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := source.Heads(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(CheapHeadsEvery)
	if _, err := source.Heads(context.Background()); err != nil || asked != 2 {
		t.Fatalf("cheap mode asked the head %d times over a range and a step past it, want 2 (%v)", asked, err)
	}
	cheap = false
	for range 2 {
		_, _ = source.Heads(context.Background())
	}
	if asked != 4 {
		t.Fatalf("full mode asked the head %d times in all, want every step", asked)
	}
}

type countingRPC struct {
	*fakeTronRPC
	asked *int
}

func (r *countingRPC) GetNowBlock(ctx context.Context) (*api.BlockExtention, error) {
	*r.asked++
	return r.fakeTronRPC.GetNowBlock(ctx)
}
