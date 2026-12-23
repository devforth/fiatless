package runtime_test

import (
	"context"
	"errors"
	"maps"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Records which block bodies the runtime asked for.
type blockLogNode struct {
	*fakeNode
	mu        sync.Mutex
	requested map[uint64]int
}

func (n *blockLogNode) BlockByNumber(ctx context.Context, number *big.Int) (*types.Block, error) {
	n.mu.Lock()
	n.requested[number.Uint64()]++
	n.mu.Unlock()
	return n.fakeNode.BlockByNumber(ctx, number)
}

func (n *blockLogNode) positions() map[uint64]int {
	n.mu.Lock()
	defer n.mu.Unlock()
	copied := make(map[uint64]int, len(n.requested))
	maps.Copy(copied, n.requested)
	return copied
}

// Provisions at head-8 with every block up to the fake node's head 41 exposed.
func provisionCatchUpRuntime(
	t *testing.T, configure func(*evmruntime.Network, *evmruntime.Config),
) (*evmruntime.Bundle, *blockLogNode, uuid.UUID, *gorm.DB) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1)
	node := &blockLogNode{fakeNode: fixture.node, requested: map[uint64]int{}}
	network := fixture.network
	network.Node = node
	config := testRuntimeConfig()
	configure(&network, &config)
	bundle, err := evmruntime.NewBundle(context.Background(), db, []evmruntime.Network{network}, config)
	if err != nil {
		t.Fatalf("compose: %v", err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	for position := uint64(34); position <= fixture.node.blockNumber; position++ {
		fixture.node.exposeEmptyBlock(position)
	}
	return bundle, node, blockchainID, db
}

func liveTaskOf(t *testing.T, bundle *evmruntime.Bundle, blockchainID uuid.UUID) tasks.Task {
	t.Helper()
	for _, task := range bundle.Tasks() {
		if task.Name == "canonical-evm-live-"+blockchainID.String() {
			return task
		}
	}
	t.Fatal("no live task composed")
	return tasks.Task{}
}

func TestAScannerBehindTheHeadDrainsAgainWithoutThePollDelay(t *testing.T) {
	bundle, _, blockchainID, db := provisionCatchUpRuntime(t, func(_ *evmruntime.Network, config *evmruntime.Config) {
		config.Schedule = runtimeconfig.ScheduleConfig{
			ScannerPollInterval: time.Hour, ScannerStaleAfter: 2 * time.Hour, LiveDrainMaxSteps: 2,
		}
	})
	scheduler, err := gocron.NewScheduler()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scheduler.Shutdown() })
	if err := tasks.Schedule(scheduler, nil, liveTaskOf(t, bundle, blockchainID)); err != nil {
		t.Fatal(err)
	}
	scheduler.Start()

	deadline := time.Now().Add(10 * time.Second)
	for loadRuntimeCheckpoint(t, db, blockchainID).NextPosition != 42 {
		if time.Now().After(deadline) {
			t.Fatalf("eight blocks at two steps per drain and an hour's poll: stopped at next_position %d",
				loadRuntimeCheckpoint(t, db, blockchainID).NextPosition)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTheLiveTaskAsksToRunAgainOnlyWhileBehind(t *testing.T) {
	bundle, _, blockchainID, db := provisionCatchUpRuntime(t, func(_ *evmruntime.Network, config *evmruntime.Config) {
		config.Schedule.LiveDrainMaxSteps = 3
	})
	live := liveTaskOf(t, bundle, blockchainID)
	if live.Again == nil {
		t.Fatal("the live task cannot ask to run again")
	}
	if err := live.Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	if next := loadRuntimeCheckpoint(t, db, blockchainID).NextPosition; next != 37 {
		t.Fatalf("one drain of three steps from 34 reached next_position %d, want 37", next)
	}
	if !live.Again() {
		t.Fatal("a drain stopped by its step budget, blocks still ahead, did not ask to run again")
	}
	for range 3 {
		if err := live.Do(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if next := loadRuntimeCheckpoint(t, db, blockchainID).NextPosition; next != 42 {
		t.Fatalf("the scanner did not reach the head: next_position %d", next)
	}
	if live.Again() {
		t.Fatal("a scanner at the head asked to run again instead of waiting out the poll")
	}
}

func TestTheLiveScannerDoesNotReadTheHeadForEveryBlockBehindIt(t *testing.T) {
	bundle, node, blockchainID, db := provisionCatchUpRuntime(t, func(*evmruntime.Network, *evmruntime.Config) {})
	before := node.calls().blockNumber
	if err := liveTaskOf(t, bundle, blockchainID).Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	if next := loadRuntimeCheckpoint(t, db, blockchainID).NextPosition; next != 42 {
		t.Fatalf("one drain from 34 reached next_position %d, want 42", next)
	}
	// Reuse reads the head at the first step, the head block and the step past it; per block it is nine.
	if reads := node.calls().blockNumber - before; reads > 5 {
		t.Fatalf("eight blocks behind the head cost %d head reads", reads)
	}
}

func TestAnOutOfRangeScannerKnobLeavesOnlyItsNetworkOut(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1)
	for _, depth := range []int{-1, runtimeconfig.MaximumLivePrefetchDepth + 1} {
		network := fixture.network
		network.PrefetchDepth = depth
		_, err := evmruntime.NewBundle(context.Background(), db, []evmruntime.Network{network}, testRuntimeConfig())
		if !errors.Is(err, evmruntime.ErrInvalidConfiguration) || !strings.Contains(err.Error(), "prefetch depth") {
			t.Fatalf("prefetch depth %d: err = %v", depth, err)
		}
		requirePinnedOn(t, err, blockchainID)
	}
}

// A network's own poll paces its live scanner; zero keeps the schedule's 10 s. Every run keeps the schedule's 8 s.
func TestANetworksScannerPollPacesItsLiveTask(t *testing.T) {
	for _, tc := range []struct{ poll, cycle, timeout time.Duration }{
		{0, runtimeconfig.DefaultScannerPollInterval, runtimeconfig.DefaultScannerDrainTimeout},
		{runtimeconfig.BSCScannerPollInterval, 3 * time.Second, runtimeconfig.DefaultScannerDrainTimeout},
	} {
		bundle, _, blockchainID, _ := provisionCatchUpRuntime(t, func(network *evmruntime.Network, _ *evmruntime.Config) {
			network.ScannerPollInterval = tc.poll
		})
		if live := liveTaskOf(t, bundle, blockchainID); *live.CycleDelay != tc.cycle || live.Timeout != tc.timeout {
			t.Fatalf("a poll of %s ran the live task every %s for %s, want every %s for %s",
				tc.poll, *live.CycleDelay, live.Timeout, tc.cycle, tc.timeout)
		}
	}
}

// One block whose reads take cost, until fast; the wait ends with its context, as an RPC call does.
type slowBlockNode struct {
	*blockLogNode
	slow  uint64
	cost  time.Duration
	reads atomic.Int64
	fast  atomic.Bool
}

func (n *slowBlockNode) BlockByNumber(ctx context.Context, number *big.Int) (*types.Block, error) {
	if number.Uint64() == n.slow && !n.fast.Load() {
		n.reads.Add(1)
		select {
		case <-time.After(n.cost):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return n.blockLogNode.BlockByNumber(ctx, number)
}

func runLiveTask(live tasks.Task) error {
	ctx, cancel := context.WithTimeout(context.Background(), live.Timeout)
	defer cancel()
	return live.Do(ctx)
}

// Slower than BSC's poll, the block commits in one run, which then starts no step; the next run drains on.
func TestABlockSlowerThanThePollCommitsInOneRun(t *testing.T) {
	var node *slowBlockNode
	bundle, _, blockchainID, db := provisionCatchUpRuntime(t, func(network *evmruntime.Network, _ *evmruntime.Config) {
		node = &slowBlockNode{blockLogNode: network.Node.(*blockLogNode), slow: 34,
			cost: runtimeconfig.BSCScannerPollInterval + 200*time.Millisecond}
		network.Node = node
		network.ScannerPollInterval = runtimeconfig.BSCScannerPollInterval
	})
	live := liveTaskOf(t, bundle, blockchainID)
	if err := runLiveTask(live); err != nil {
		t.Fatalf("a block read in %s failed its run: %v", node.cost, err)
	}
	if next := loadRuntimeCheckpoint(t, db, blockchainID).NextPosition; next != 35 || !live.Again() {
		t.Fatalf("the run past its poll reached next_position %d (again: %v), want 35 and to run again at once",
			next, live.Again())
	}
	if err := runLiveTask(live); err != nil {
		t.Fatal(err)
	}
	if next := loadRuntimeCheckpoint(t, db, blockchainID).NextPosition; next != 42 || node.reads.Load() != 1 {
		t.Fatalf("the next run reached next_position %d, the slow block read %d times; want 42 and once",
			next, node.reads.Load())
	}
}

// Reads longer than the whole run fail it naming the run, the network and the latency its node must keep, and name
// the wait on the checkpoint, where readiness reads it; once the node answers in time, the next run commits the block
// and the name goes.
func TestABlockSlowerThanTheRunFailsItNamingTheRun(t *testing.T) {
	var node *slowBlockNode
	bundle, _, blockchainID, db := provisionCatchUpRuntime(t, func(network *evmruntime.Network, config *evmruntime.Config) {
		config.Schedule.ScannerDrainTimeout = time.Second
		node = &slowBlockNode{blockLogNode: network.Node.(*blockLogNode), slow: 34, cost: 2 * time.Second}
		network.Node = node
		network.NodeCallBound = runtimeconfig.BSCNodeCallBound
	})
	live := liveTaskOf(t, bundle, blockchainID)
	err := runLiveTask(live)
	if !errors.Is(err, scan.ErrStepInterrupted) ||
		!strings.Contains(err.Error(), "no block finished inside the live scanner's 1s run on network eip155:1: ") ||
		!strings.Contains(err.Error(), "together well inside that, each well under 700ms to keep pace") ||
		!strings.Contains(err.Error(), "(see https://devforth.github.io/fiatless/operate/connect/evm-nodes#waiting-on-the-node)") {
		t.Fatalf("a block slower than its run: %v", err)
	}
	checkpoint := loadRuntimeCheckpoint(t, db, blockchainID)
	if checkpoint.NextPosition != 34 || checkpoint.LastError == nil || *checkpoint.LastError != chainevm.NodeSlowerThanRun {
		t.Fatalf("the cut run left next_position %d and last_error %v, want 34 and %s", checkpoint.NextPosition,
			checkpoint.LastError, chainevm.NodeSlowerThanRun)
	}

	node.fast.Store(true)
	if err := runLiveTask(live); err != nil {
		t.Fatalf("a node answering in time again: %v", err)
	}
	if checkpoint = loadRuntimeCheckpoint(t, db, blockchainID); checkpoint.NextPosition <= 34 || checkpoint.LastError != nil {
		t.Fatalf("the next run left next_position %d and last_error %v, want past 34 and none",
			checkpoint.NextPosition, checkpoint.LastError)
	}
}

// A step another replica committed during the run is not a slow node: nothing is named.
func TestARunCutBesideAStepCommittedDuringItNamesNothing(t *testing.T) {
	bundle, _, blockchainID, db := provisionCatchUpRuntime(t, func(network *evmruntime.Network, config *evmruntime.Config) {
		config.Schedule.ScannerDrainTimeout = time.Second
		network.Node = &slowBlockNode{blockLogNode: network.Node.(*blockLogNode), slow: 34, cost: 2 * time.Second}
	})
	committed := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		committed <- db.Exec(`UPDATE chain_sync_checkpoints SET last_successful_scan_at = CURRENT_TIMESTAMP
			WHERE blockchain_id = ?`, blockchainID).Error
	}()
	if err := runLiveTask(liveTaskOf(t, bundle, blockchainID)); !errors.Is(err, scan.ErrStepInterrupted) {
		t.Fatalf("a block slower than its run: %v", err)
	}
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
	if reason := loadRuntimeCheckpoint(t, db, blockchainID).LastError; reason != nil {
		t.Fatalf("named %s beside a step committed during the run", *reason)
	}
}

// A cut run's name lands only on a checkpoint left as the cut found it. It overwrote the reorg fence's name, and the
// reason a wedged network's block is gone from its node, which fiatless reanchor then refused; it also landed on the
// lease another replica had claimed since.
func TestACutRunKeepsTheNameAndTheLeaseItFinds(t *testing.T) {
	slow := func(network *evmruntime.Network, config *evmruntime.Config) {
		config.Schedule.ScannerDrainTimeout = time.Second
		network.Node = &slowBlockNode{blockLogNode: network.Node.(*blockLogNode), slow: 34, cost: 2 * time.Second}
	}
	for _, held := range []string{"reorg_projection_pending", "decode_failed", chainevm.NodeStateUnavailable,
		chainevm.NodeHistoryUnavailable, chainevm.NodeResponseTooLarge} {
		t.Run(held, func(t *testing.T) {
			bundle, _, blockchainID, db := provisionCatchUpRuntime(t, slow)
			testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints SET last_error = ?, scanner_stale = true
				WHERE blockchain_id = ?`, held, blockchainID)
			if err := runLiveTask(liveTaskOf(t, bundle, blockchainID)); !errors.Is(err, scan.ErrStepInterrupted) {
				t.Fatalf("a block slower than its run: %v", err)
			}
			if got := loadRuntimeCheckpoint(t, db, blockchainID).LastError; got == nil || *got != held {
				t.Fatalf("last_error %v after a cut run, want %s kept", got, held)
			}
		})
	}
	t.Run("a replica holding the checkpoint", func(t *testing.T) {
		bundle, _, blockchainID, db := provisionCatchUpRuntime(t, slow)
		testutil.ReplicaClaimsReturnedLease(t, db)
		if err := runLiveTask(liveTaskOf(t, bundle, blockchainID)); !errors.Is(err, scan.ErrStepInterrupted) {
			t.Fatalf("a block slower than its run: %v", err)
		}
		checkpoint := loadRuntimeCheckpoint(t, db, blockchainID)
		if checkpoint.LeaseOwner == nil || *checkpoint.LeaseOwner != "replica-b" || checkpoint.LastError != nil {
			t.Fatalf("lease owner %v and last_error %v, want replica-b's checkpoint left alone",
				checkpoint.LeaseOwner, checkpoint.LastError)
		}
	})
	t.Run("the lane's own name", func(t *testing.T) {
		bundle, _, blockchainID, db := provisionCatchUpRuntime(t, slow)
		testutil.MustExec(t, db, `UPDATE chain_sync_checkpoints SET last_error = ?, scanner_stale = true
			WHERE blockchain_id = ?`, chainevm.NodeTraceFailed, blockchainID)
		if err := runLiveTask(liveTaskOf(t, bundle, blockchainID)); !errors.Is(err, scan.ErrStepInterrupted) {
			t.Fatalf("a block slower than its run: %v", err)
		}
		if got := loadRuntimeCheckpoint(t, db, blockchainID).LastError; got == nil || *got != chainevm.NodeSlowerThanRun {
			t.Fatalf("last_error %v after a cut run, want the trace's name replaced by %s", got, chainevm.NodeSlowerThanRun)
		}
	})
}

// A run a shutdown cut is not a slow node: nothing is named, and its error claims no budget.
func TestARunCutByAShutdownNamesNothing(t *testing.T) {
	bundle, _, blockchainID, db := provisionCatchUpRuntime(t, func(network *evmruntime.Network, _ *evmruntime.Config) {
		network.Node = &slowBlockNode{blockLogNode: network.Node.(*blockLogNode), slow: 34, cost: 2 * time.Second}
	})
	live := liveTaskOf(t, bundle, blockchainID)
	ctx, cancel := context.WithTimeout(context.Background(), live.Timeout)
	defer cancel()
	time.AfterFunc(300*time.Millisecond, cancel)
	if err := live.Do(ctx); !errors.Is(err, scan.ErrStepInterrupted) || strings.Contains(err.Error(), "no block finished") {
		t.Fatalf("a run a shutdown cut: %v", err)
	}
	if reason := loadRuntimeCheckpoint(t, db, blockchainID).LastError; reason != nil {
		t.Fatalf("named %s for a run a shutdown cut", *reason)
	}
}

// Past the schedule's poll the watchdog would call a healthy scanner stale.
func TestAnOutOfRangeScannerPollLeavesOnlyItsNetworkOut(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := uuid.New()
	fixture := seedRuntimeNetwork(t, db, blockchainID, 1)
	for _, poll := range []time.Duration{-time.Second, runtimeconfig.DefaultScannerPollInterval + time.Nanosecond} {
		network := fixture.network
		network.ScannerPollInterval = poll
		_, err := evmruntime.NewBundle(context.Background(), db, []evmruntime.Network{network}, testRuntimeConfig())
		if !errors.Is(err, evmruntime.ErrInvalidConfiguration) || !strings.Contains(err.Error(), "scanner poll interval") {
			t.Fatalf("scanner poll %s: err = %v", poll, err)
		}
		requirePinnedOn(t, err, blockchainID)
	}
}

func TestANetworksPrefetchDepthBoundsTheBlocksInFlight(t *testing.T) {
	bundle, node, blockchainID, _ := provisionCatchUpRuntime(t, func(network *evmruntime.Network, config *evmruntime.Config) {
		config.Schedule.LiveDrainMaxSteps = 1
		network.PrefetchDepth = 2
	})
	if err := liveTaskOf(t, bundle, blockchainID).Do(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(node.positions()) < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	requested := node.positions()
	if len(requested) != 3 || requested[34] == 0 || requested[35] == 0 || requested[36] == 0 {
		t.Fatalf("one committed block and a prefetch depth of 2 requested %v, want 34, 35 and 36", requested)
	}
}
