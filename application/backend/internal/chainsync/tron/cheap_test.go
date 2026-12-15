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
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"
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

// Asked only past a listed token's logs, and cheapSource lists none.
func (noLogs) BlockHash(context.Context, uint64) (string, error) {
	return "", errors.New("noLogs holds no block")
}

func cheapSource(t *testing.T, rpc interface {
	RPC
	RangeRPC
}, watched ...byte) *RPCSource {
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

// A node whose info reads are cut after left answers, as a read's deadline cuts them; asked counts each answer.
type cuttingRanges struct {
	*fakeRanges
	left  int
	asked map[string]int
}

func (r *cuttingRanges) GetTransactionInfoByID(ctx context.Context, id []byte) (*core.TransactionInfo, error) {
	if r.left == 0 {
		return nil, context.DeadlineExceeded
	}
	r.left--
	r.asked[hex.EncodeToString(id)]++
	return r.fakeRanges.GetTransactionInfoByID(ctx, id)
}

// Block 7 with five transfers to the watched 0x11, read once and cut after three infos.
func cutBlock(t *testing.T) (*cuttingRanges, *RPCSource) {
	t.Helper()
	var transactions []*api.TransactionExtention
	var infos []*core.TransactionInfo
	for seed := byte(0x31); seed < 0x36; seed++ {
		transactions = append(transactions, transferTransaction(t, seed, 0x44, 0x11, 1))
		infos = append(infos, successInfo(seed, 0))
	}
	rpc := &cuttingRanges{left: 3, asked: map[string]int{}, fakeRanges: &fakeRanges{reserved: map[string]bool{},
		fakeTronRPC: &fakeTronRPC{blocks: map[int64]*api.BlockExtention{7: testBlock(7, 7, 6, transactions...)},
			infos: map[int64][]*core.TransactionInfo{7: infos}}}}
	source := cheapSource(t, rpc, 0x11)
	source.heads = scan.Heads{Observed: scan.Head{Position: 7}}
	if _, err := source.Block(context.Background(), 7); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the cut read = %v", err)
	}
	rpc.left = math.MaxInt
	return rpc, source
}

// A read cut midway keeps the infos it got: the next asks only for the rest, so each read advances however many
// transactions of a watched address the block holds, and none is paid for twice.
func TestACutCheapReadResumesPastTheInfosItGot(t *testing.T) {
	rpc, source := cutBlock(t)
	envelope, err := source.Block(context.Background(), 7)
	if err != nil || len(envelope.Observations) != 5 {
		t.Fatalf("the read after the cut = %d observations, %v", len(envelope.Observations), err)
	}
	for id, asked := range rpc.asked {
		if asked != 1 {
			t.Errorf("info %s asked %d times", id, asked)
		}
	}
	if len(rpc.asked) != 5 {
		t.Fatalf("%d infos asked, want the block's 5", len(rpc.asked))
	}
}

// Prefetches read a range whole and serve its blocks before the scanner's own range, starting lower, reads them
// again: their infos stay kept, so that range pays for none of them twice.
func TestAPrefetchedRangesInfosAreNotPaidForAgainByARangeStartingLower(t *testing.T) {
	var transactions []*api.TransactionExtention
	var infos []*core.TransactionInfo
	for seed := byte(0x31); seed < 0x36; seed++ {
		transactions = append(transactions, transferTransaction(t, seed, 0x44, 0x11, 1))
		infos = append(infos, successInfo(seed, 0))
	}
	rpc := &cuttingRanges{left: math.MaxInt, asked: map[string]int{}, fakeRanges: &fakeRanges{reserved: map[string]bool{},
		fakeTronRPC: &fakeTronRPC{blocks: map[int64]*api.BlockExtention{6: testBlock(6, 6, 5), 7: testBlock(7, 7, 6),
			8: testBlock(8, 8, 7, transactions...)}, infos: map[int64][]*core.TransactionInfo{8: infos}}}}
	source := cheapSource(t, rpc, 0x11)
	source.heads = scan.Heads{Observed: scan.Head{Position: 8}}
	for _, position := range []uint64{7, 8, 6} {
		if envelope, err := source.Block(context.Background(), position); err != nil || envelope.Position != position {
			t.Fatalf("block %d read as %v", position, err)
		}
	}
	for id, asked := range rpc.asked {
		if asked != 1 {
			t.Errorf("info %s asked %d times", id, asked)
		}
	}
	if len(rpc.asked) != 5 || len(rpc.fakeRanges.asked) != 2 {
		t.Fatalf("%d infos asked over ranges %v, want the block's 5 over [7, 8] and [6, 8]", len(rpc.asked),
			rpc.fakeRanges.asked)
	}
}

// What a cut read got belongs to the block it read: another fork's block at the height is read from the node again.
func TestACutReadsInfosAreNeverServedForAnotherBlock(t *testing.T) {
	rpc, source := cutBlock(t)
	rpc.blocks[7] = testBlock(7, 0x77, 6, rpc.blocks[7].Transactions...)
	envelope, err := source.Block(context.Background(), 7)
	if err != nil || len(envelope.Observations) != 5 || envelope.Hash != hex.EncodeToString(rawHash(0x77)) {
		t.Fatalf("the other fork's block 7 = %s with %d observations, %v", envelope.Hash, len(envelope.Observations),
			err)
	}
	for seed := byte(0x31); seed < 0x34; seed++ {
		if asked := rpc.asked[hex.EncodeToString(rawHash(seed))]; asked != 2 {
			t.Errorf("info %x asked %d times, want once for each block", seed, asked)
		}
	}
}

// A cut range keeps the blocks it finished, so the next read starts in the block it stopped in: each read reuses that
// block's infos, so they stay kept however long it takes to pay for, and none is paid twice.
func TestACutRangeServesWhatItFinishedAndKeepsTheInfosOfTheBlockItStoppedIn(t *testing.T) {
	var later []*api.TransactionExtention
	var laterInfos []*core.TransactionInfo
	for seed := byte(0x41); seed < 0x45; seed++ {
		later = append(later, transferTransaction(t, seed, 0x55, 0x11, 1))
		laterInfos = append(laterInfos, successInfo(seed, 0))
	}
	rpc := &cuttingRanges{asked: map[string]int{}, fakeRanges: &fakeRanges{reserved: map[string]bool{},
		fakeTronRPC: &fakeTronRPC{blocks: map[int64]*api.BlockExtention{
			7: testBlock(7, 7, 6, transferTransaction(t, 0x31, 0x55, 0x11, 1), transferTransaction(t, 0x32, 0x55, 0x11, 1)),
			8: testBlock(8, 8, 7, later...),
		}, infos: map[int64][]*core.TransactionInfo{7: {successInfo(0x31, 0), successInfo(0x32, 0)}, 8: laterInfos}}}}
	source := cheapSource(t, rpc, 0x11)
	source.heads = scan.Heads{Observed: scan.Head{Position: 8}}
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	source.clock = func() time.Time { return now }
	rpc.left = 3
	if _, err := source.Block(context.Background(), 7); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a read cut in block 8 = %v", err)
	}
	envelope, err := source.Block(context.Background(), 7)
	if err != nil || len(envelope.Observations) != 2 {
		t.Fatalf("block 7, which the cut read finished = %d observations, %v", len(envelope.Observations), err)
	}
	// The second read of block 8 is cut before it pays for a new info; the third keeps one more than infosKeptFor after
	// its first.
	for _, left := range []int{0, 1} {
		now = now.Add(infosKeptFor - time.Minute)
		rpc.left = left
		if _, err := source.Block(context.Background(), 8); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a read of block 8 cut after %d new infos = %v", left, err)
		}
	}
	rpc.left = math.MaxInt
	if envelope, err = source.Block(context.Background(), 8); err != nil || len(envelope.Observations) != 4 {
		t.Fatalf("block 8 read whole = %d observations, %v", len(envelope.Observations), err)
	}
	for id, asked := range rpc.asked {
		if asked != 1 {
			t.Errorf("info %s asked %d times", id, asked)
		}
	}
	if len(rpc.asked) != 6 || len(rpc.fakeRanges.asked) != 4 || rpc.fakeRanges.asked[1] != [2]int64{8, 9} {
		t.Fatalf("%d infos asked over ranges %v, want the 6 over [7, 9) and then block 8's alone", len(rpc.asked),
			rpc.fakeRanges.asked)
	}
}

// A hostile node's info may reach the client's receive limit: one past what the cache holds is read again, not held.
func TestAnInfoPastWhatTheCacheHoldsIsReadAgain(t *testing.T) {
	large := successInfo(0x32, 0)
	large.Log = []*core.TransactionInfo_Log{{Data: make([]byte, infosKeptBytes)}}
	rpc := &cuttingRanges{left: math.MaxInt, asked: map[string]int{}, fakeRanges: &fakeRanges{reserved: map[string]bool{},
		fakeTronRPC: &fakeTronRPC{blocks: map[int64]*api.BlockExtention{7: testBlock(7, 7, 6,
			transferTransaction(t, 0x31, 0x55, 0x11, 1), transferTransaction(t, 0x32, 0x55, 0x11, 1))},
			infos: map[int64][]*core.TransactionInfo{7: {successInfo(0x31, 0), large}}}}}
	source := cheapSource(t, rpc, 0x11)
	for range 2 {
		if _, err := source.History().Block(context.Background(), 7); err != nil {
			t.Fatal(err)
		}
	}
	small, past := rpc.asked[hex.EncodeToString(rawHash(0x31))], rpc.asked[hex.EncodeToString(rawHash(0x32))]
	if small != 1 || past != 2 {
		t.Fatalf("the small info asked %d times and the one past the cap %d, want 1 and 2", small, past)
	}
}

// A node that records the time each info call's context leaves it, -1 for none.
type boundedRanges struct {
	*fakeRanges
	left []time.Duration
}

func (r *boundedRanges) GetTransactionInfoByID(ctx context.Context, id []byte) (*core.TransactionInfo, error) {
	left := time.Duration(-1)
	if deadline, ok := ctx.Deadline(); ok {
		left = time.Until(deadline)
	}
	r.left = append(r.left, left)
	return r.fakeRanges.GetTransactionInfoByID(ctx, id)
}

// A prefetch never queues for the range read the step's own holds, and stops its own within prefetchRangeFor, so a
// step waits behind a prefetch no longer; the step's own read keeps its time.
func TestAPrefetchHoldsTheRangeReadBriefly(t *testing.T) {
	rpc := &boundedRanges{fakeRanges: &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{
		blocks: map[int64]*api.BlockExtention{7: testBlock(7, 7, 6, transferTransaction(t, 0x31, 0x44, 0x11, 1)),
			8: testBlock(8, 8, 7, transferTransaction(t, 0x41, 0x44, 0x11, 1))},
		infos: map[int64][]*core.TransactionInfo{7: {successInfo(0x31, 0)}, 8: {successInfo(0x41, 0)}}}}}
	source := cheapSource(t, rpc, 0x11)
	source.heads = scan.Heads{Observed: scan.Head{Position: 7}}
	prefetch := httpclient.WithBackgroundPriority(context.Background())
	source.rangeMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := source.Block(prefetch, 7)
		done <- err
	}()
	select {
	case err := <-done:
		source.rangeMu.Unlock()
		if err == nil || len(rpc.asked) != 0 {
			t.Fatalf("a prefetch beside the step's read = %v after asking %v, want it given up at once", err, rpc.asked)
		}
	case <-time.After(5 * time.Second):
		source.rangeMu.Unlock()
		<-done
		t.Fatal("a prefetch waited for the range read the step's own holds")
	}
	if _, err := source.Block(prefetch, 7); err != nil {
		t.Fatal(err)
	}
	source.heads = scan.Heads{Observed: scan.Head{Position: 8}}
	if _, err := source.Block(context.Background(), 8); err != nil {
		t.Fatal(err)
	}
	if len(rpc.left) != 2 || rpc.left[0] < 0 || rpc.left[0] > prefetchRangeFor || rpc.left[1] >= 0 {
		t.Fatalf("time left to the prefetch's info call and the step's: %v, want at most %s and none", rpc.left,
			prefetchRangeFor)
	}
}

// Between two head reads the head moves 10 blocks or 11: the 11th is read in the same range, never in one of its own.
func TestTheBlocksBetweenTwoHeadReadsAreOneRange(t *testing.T) {
	blocks := map[int64]*api.BlockExtention{}
	for number := int64(7); number <= 17; number++ {
		blocks[number] = testBlock(number, byte(number), byte(number-1))
	}
	rpc := &fakeRanges{reserved: map[string]bool{}, fakeTronRPC: &fakeTronRPC{blocks: blocks}}
	source := cheapSource(t, rpc)
	source.heads = scan.Heads{Observed: scan.Head{Position: 17}}
	for position := uint64(7); position <= 17; position++ {
		if envelope, err := source.Block(context.Background(), position); err != nil || envelope.Position != position {
			t.Fatalf("block %d read as %v", position, err)
		}
	}
	if len(rpc.asked) != 1 || rpc.asked[0] != [2]int64{7, 18} {
		t.Fatalf("ranges asked %v, want the 11 blocks in one", rpc.asked)
	}
}

// A block never read whole, as a fork's, keeps its infos only infosKeptFor past the last it got.
func TestACutReadsInfosAreDroppedOnceTheyOutliveTheirTime(t *testing.T) {
	rpc, source := cutBlock(t)
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC).Add(infosKeptFor)
	source.clock = func() time.Time { return now }
	rpc.blocks[8] = testBlock(8, 8, 7, transferTransaction(t, 0x41, 0x44, 0x11, 1), transferTransaction(t, 0x42,
		0x44, 0x11, 1))
	rpc.infos[8] = []*core.TransactionInfo{successInfo(0x41, 0), successInfo(0x42, 0)}
	rpc.left = 1
	if _, err := source.History().Block(context.Background(), 8); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("block 8's cut read = %v", err)
	}
	if _, kept := source.infos[hex.EncodeToString(rawHash(7))]; kept || len(source.infos) != 1 {
		t.Fatalf("kept %d blocks' infos, block 7's %t, %s after they were read", len(source.infos), kept,
			infosKeptFor)
	}
}
