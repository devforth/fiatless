package runtime_test

import (
	"context"
	"fmt"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Once hung, accepts every call and answers none until the caller gives up.
type hungEVMNode struct {
	*fakeNode
	hang atomic.Bool
}

func (n *hungEVMNode) wait(ctx context.Context) {
	if n.hang.Load() {
		<-ctx.Done()
	}
}

func (n *hungEVMNode) BlockNumber(ctx context.Context) (uint64, error) {
	n.wait(ctx)
	return n.fakeNode.BlockNumber(ctx)
}

func (n *hungEVMNode) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	n.wait(ctx)
	return n.fakeNode.HeaderByNumber(ctx, number)
}

func (n *hungEVMNode) BlockByNumber(ctx context.Context, number *big.Int) (*types.Block, error) {
	n.wait(ctx)
	return n.fakeNode.BlockByNumber(ctx, number)
}

type checkpointTimes struct {
	Next          int64     `gorm:"column:next_position"`
	LastSuccess   time.Time `gorm:"column:last_successful_scan_at"`
	Updated       time.Time `gorm:"column:updated_at"`
	SuccessAgeSec float64   `gorm:"column:success_age"`
}

// Before the fix, three replicas' contended runs cleared the shared streak between the holder's failures.
func TestTheEVMLiveLaneStreakSeesAHungNodeWhateverTheReplicaCount(t *testing.T) {
	// Three replicas hold the other counts: the lease holder fails on the node while the other two contend.
	for _, replicas := range []int{3} {
		t.Run(fmt.Sprintf("%d replicas", replicas), func(t *testing.T) {
			ownerDB := testutil.NewPostgresDB(t)
			db, err := gorm.Open(postgres.Open(
				testutil.PostgresRoleDSN(t, ownerDB, testutil.PostgresRuntimeRole)), &gorm.Config{})
			if err != nil {
				t.Fatalf("open the runtime role: %v", err)
			}
			t.Cleanup(func() {
				if sqlDB, err := db.DB(); err == nil {
					_ = sqlDB.Close()
				}
			})
			blockchainID := uuid.New()
			fixture := seedRuntimeNetwork(t, ownerDB, blockchainID, 56)
			node := &hungEVMNode{fakeNode: fixture.node}
			network := fixture.network
			network.Node = node
			live := "canonical-evm-live-" + blockchainID.String()

			var lanes []tasks.Task
			for replica := range replicas {
				config := testRuntimeConfig()
				config.Owner = fmt.Sprintf("replica-%d", replica)
				config.Schedule = runtimeconfig.ScheduleConfig{ScannerPollInterval: time.Second, ScannerDrainTimeout: time.Second}
				bundle, err := evmruntime.NewBundle(context.Background(), db, []evmruntime.Network{network}, config)
				if err != nil {
					t.Fatalf("compose replica %d: %v", replica, err)
				}
				if err := bundle.Provision(context.Background()); err != nil {
					t.Fatalf("provision replica %d: %v", replica, err)
				}
				for _, task := range bundle.Tasks() {
					if task.Name == live {
						lanes = append(lanes, task)
					}
				}
			}
			if len(lanes) != replicas {
				t.Fatalf("composed %d live tasks for %d replicas", len(lanes), replicas)
			}
			for position := uint64(34); position <= fixture.node.blockNumber; position++ {
				fixture.node.exposeEmptyBlock(position)
			}
			if err := lanes[0].Do(context.Background()); err != nil {
				t.Fatalf("scan to the node's head: %v", err)
			}
			read := func() checkpointTimes {
				t.Helper()
				var times checkpointTimes
				if err := db.Raw(`SELECT next_position, last_successful_scan_at, updated_at,
					       extract(epoch FROM clock_timestamp() - last_successful_scan_at) AS success_age
					  FROM chain_sync_checkpoints WHERE blockchain_id = ?`, blockchainID).Scan(&times).Error; err != nil {
					t.Fatal(err)
				}
				return times
			}
			before := read()
			if before.Next != 42 {
				t.Fatalf("the healthy scan stopped at next_position %d, want 42", before.Next)
			}

			node.hang.Store(true)
			hungAt := time.Now()
			// Quicker than the drain timeout, so the other replicas run many times while one holds the lease.
			cadence := 150 * time.Millisecond
			var schedulers []gocron.Scheduler
			stop := func() {
				for _, scheduler := range schedulers {
					_ = scheduler.Shutdown()
				}
			}
			t.Cleanup(stop)
			for replica, lane := range lanes {
				lane.CycleDelay = &cadence
				scheduler, err := gocron.NewScheduler()
				if err != nil {
					t.Fatal(err)
				}
				if err := tasks.Schedule(scheduler, db, lane); err != nil {
					t.Fatalf("schedule replica %d: %v", replica, err)
				}
				schedulers = append(schedulers, scheduler)
				scheduler.Start()
				time.Sleep(50 * time.Millisecond)
			}

			var streak int64
			for time.Since(hungAt) < 5*time.Second || streak < 3 {
				if time.Since(hungAt) > 40*time.Second {
					t.Fatalf("%d replicas: the hung lane's shared streak stayed at %d; LaneFailingEveryCycle "+
						"and ReplicaNotReady need 3", replicas, streak)
				}
				_ = db.Raw(`SELECT consecutive_failures FROM task_health WHERE task_name = ?`, live).Row().Scan(&streak)
				time.Sleep(100 * time.Millisecond)
			}
			// ScannerBehindHead ages a stream from its last successful step; claims and failures move only updated_at.
			stalled := read()
			if !stalled.LastSuccess.Equal(before.LastSuccess) || stalled.SuccessAgeSec < time.Since(hungAt).Seconds()-2 {
				t.Fatalf("%d replicas: the last successful step moved from %s to %s while the node was hung",
					replicas, before.LastSuccess, stalled.LastSuccess)
			}
			if !stalled.Updated.After(before.Updated) {
				t.Fatalf("%d replicas: no claim or failure touched the checkpoint, so the node was never asked", replicas)
			}

			stop()
			var health struct{ Runs, Successes, Failures int64 }
			if err := db.Raw(`SELECT run_count AS runs, success_count AS successes, failure_count AS failures
				FROM task_health WHERE task_name = ?`, live).Scan(&health).Error; err != nil {
				t.Fatal(err)
			}
			if next := read().Next; next != 42 || health.Successes != 0 {
				t.Fatalf("the hung lane advanced to %d with %d successes", next, health.Successes)
			}
			contended := health.Runs - health.Successes - health.Failures
			if replicas > 1 && contended == 0 {
				t.Fatalf("no run found the lease held (%+v), so the replicas never contended", health)
			}
			t.Logf("%d replicas, node hung %.1fs: streak %d, %d failed runs, %d contended, last success %.1fs ago",
				replicas, time.Since(hungAt).Seconds(), streak, health.Failures, contended, stalled.SuccessAgeSec)
		})
	}
}
