package server

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/models"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A Nile node at head 4 that, once hung, answers each call only when its gateway gives up.
type hungTronNode struct {
	mu      sync.Mutex
	blocks  map[int64]*api.BlockExtention
	hang    atomic.Bool
	hangFor time.Duration
}

func (n *hungTronNode) wait(ctx context.Context) error {
	if !n.hang.Load() {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(n.hangFor):
		return errors.New("rpc error: code = DeadlineExceeded desc = upstream request timeout")
	}
}

func (n *hungTronNode) GetNowBlock(ctx context.Context) (*api.BlockExtention, error) {
	if err := n.wait(ctx); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.blocks[int64(len(n.blocks)-1)], nil
}

func (n *hungTronNode) GetBlockByNum(ctx context.Context, number int64) (*api.BlockExtention, error) {
	if err := n.wait(ctx); err != nil {
		return nil, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	block, ok := n.blocks[number]
	if !ok {
		return nil, fmt.Errorf("no Tron block %d", number)
	}
	return block, nil
}

func (n *hungTronNode) GetTransactionInfoByBlockNum(ctx context.Context, _ int64) ([]*core.TransactionInfo, error) {
	return []*core.TransactionInfo{}, n.wait(ctx)
}

func newHungTronNode(t *testing.T) *hungTronNode {
	t.Helper()
	suffix, err := hex.DecodeString(strings.TrimPrefix(tronruntime.NileReference, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	hash := func(seed int64) []byte {
		raw := make([]byte, 32)
		raw[31] = byte(seed)
		return raw
	}
	blocks := map[int64]*api.BlockExtention{}
	parent := hash(0xff)
	for number := int64(0); number <= 4; number++ {
		id := hash(number)
		if number == 0 {
			id = make([]byte, 32)
			copy(id[28:], suffix)
		}
		blocks[number] = &api.BlockExtention{Blockid: id, BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{
			Number: number, ParentHash: parent, Timestamp: time.Now().Add(-time.Minute).UnixMilli(),
		}}}
		parent = id
	}
	return &hungTronNode{blocks: blocks, hangFor: time.Second}
}

type tronReplicas struct {
	db         *gorm.DB
	node       *hungTronNode
	network    uuid.UUID
	live       string
	ageSeries  string
	schedulers []gocron.Scheduler
}

// Real Tron runtimes on the runtime role at the node's head, each running its live task on its own scheduler.
func startTronReplicas(t *testing.T, replicas int, hang bool) *tronReplicas {
	t.Helper()
	ownerDB := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	for _, row := range []any{
		&models.Coin{ID: coinID, Code: "trx-" + coinID.String(), Name: "Tronix", Symbol: "TRX"},
		&models.Chain{ID: chainID, Code: "tron-" + chainID.String(), Name: "Tron", Symbol: "TRX",
			NativeCoinID: &coinID, IsActive: true},
		&models.Blockchain{ID: blockchainID, ChainID: chainID, Name: "Tron replicas", Symbol: "TRX",
			Network: models.BlockchainNetwork(models.TronTestnetNile)},
	} {
		if err := ownerDB.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed Tron network %T: %v", row, err)
		}
	}
	r := &tronReplicas{
		db: openRuntimeDatabase(t, ownerDB), node: newHungTronNode(t), network: blockchainID,
		live: "canonical-tron-live-" + blockchainID.String(),
		ageSeries: fmt.Sprintf(`fiatless_chain_sync_checkpoint_age_seconds{network="tron-%s",network_id="%s",stream="%s"}`,
			chainID, blockchainID, tron.Stream),
	}
	network := tronruntime.Network{BlockchainID: blockchainID, Reference: tronruntime.NileReference}
	var live []tasks.Task
	for replica := range replicas {
		bundle, err := tronruntime.New(r.db, r.node, network, tronruntime.Config{
			Owner: fmt.Sprintf("replica-%d", replica), RequiredConfirmations: 2, MaxReorgDepth: 16,
		})
		if err != nil {
			t.Fatalf("compose replica %d: %v", replica, err)
		}
		if err := bundle.Provision(context.Background()); err != nil {
			t.Fatalf("provision replica %d: %v", replica, err)
		}
		for _, task := range bundle.Tasks() {
			if task.Name == r.live {
				live = append(live, task)
			}
		}
	}
	if len(live) != replicas {
		t.Fatalf("composed %d live tasks for %d replicas", len(live), replicas)
	}
	if err := live[0].Do(context.Background()); err != nil {
		t.Fatalf("scan to the node's head: %v", err)
	}
	if next := r.nextPosition(t); next != 5 {
		t.Fatalf("the healthy scan stopped at next_position %d, want 5", next)
	}
	r.node.hang.Store(hang)

	// Quicker than production's 3 s, so the other replicas run many times while one holds the lease.
	cadence := 150 * time.Millisecond
	for replica, task := range live {
		task.CycleDelay = &cadence
		scheduler, err := gocron.NewScheduler()
		if err != nil {
			t.Fatal(err)
		}
		if err := tasks.Schedule(scheduler, r.db, task); err != nil {
			t.Fatalf("schedule replica %d: %v", replica, err)
		}
		r.schedulers = append(r.schedulers, scheduler)
		scheduler.Start()
		time.Sleep(50 * time.Millisecond)
	}
	t.Cleanup(r.stop)
	return r
}

func (r *tronReplicas) stop() {
	for _, scheduler := range r.schedulers {
		_ = scheduler.Shutdown()
	}
}

func (r *tronReplicas) nextPosition(t *testing.T) int64 {
	t.Helper()
	var next int64
	if err := r.db.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE stream = ?`, tron.Stream).
		Row().Scan(&next); err != nil {
		t.Fatalf("read the checkpoint: %v", err)
	}
	return next
}

// The scanner alerts' inputs, as one replica's scrape and /readyz report them.
type scannerAlertInputs struct {
	consecutiveFailures float64 // LaneFailingEveryCycle: >= 3
	ready               float64 // ReplicaNotReady: == 0
	tasksCheckFailed    bool
	checkpointAge       float64 // ScannerStreamStalled: > 900
}

func (r *tronReplicas) sample(t *testing.T) scannerAlertInputs {
	t.Helper()
	probe := &readinessProbe{db: r.db, scheduler: r.schedulers[0], networks: []uuid.UUID{r.network}}
	rendered, err := newMetricsCollector(r.db, r.schedulers[0], probe.report).render(context.Background())
	if err != nil {
		t.Fatalf("scrape: %v", err)
	}
	var inputs scannerAlertInputs
	inputs.consecutiveFailures, _ = gaugeValue(rendered, `fiatless_task_consecutive_failures{task="`+r.live+`"}`)
	inputs.ready, _ = gaugeValue(rendered, "fiatless_ready")
	inputs.tasksCheckFailed = probe.checkTasks(context.Background()).Status == checkFailed
	var ok bool
	if inputs.checkpointAge, ok = gaugeValue(rendered, r.ageSeries); !ok {
		t.Fatalf("%s is not exported:\n%s", r.ageSeries, rendered)
	}
	return inputs
}

// Before the fix, contended runs cleared the shared streak and every claim refreshed the age: only one replica paged.
func TestEveryScannerAlertSeesAHungTronNodeWhateverTheReplicaCount(t *testing.T) {
	testutil.Budget(t)
	for _, replicas := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("%d replicas", replicas), func(t *testing.T) {
			r := startTronReplicas(t, replicas, true)
			hungAt := time.Now()
			var inputs scannerAlertInputs
			paged := false
			for {
				inputs = r.sample(t)
				// Five hangs at least: a claim's or failure's age would stay near one.
				if inputs.consecutiveFailures >= 3 && inputs.tasksCheckFailed && inputs.ready == 0 &&
					time.Since(hungAt) > 5*r.node.hangFor {
					paged = true
					break
				}
				if time.Since(hungAt) > 40*time.Second {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			hung := time.Since(hungAt).Seconds()
			if !paged {
				t.Fatalf("%d replicas, node hung %.0fs: consecutive failures %v (LaneFailingEveryCycle needs 3), "+
					"tasks check failed %v and fiatless_ready %v (ReplicaNotReady)",
					replicas, hung, inputs.consecutiveFailures, inputs.tasksCheckFailed, inputs.ready)
			}
			if inputs.checkpointAge < hung-2 {
				t.Fatalf("%d replicas: fiatless_chain_sync_checkpoint_age_seconds = %.1f after a %.0fs hang: "+
					"ScannerStreamStalled reads the claims and failures, not the last successful step",
					replicas, inputs.checkpointAge, hung)
			}

			r.stop()
			var health struct{ Runs, Successes, Failures int64 }
			if err := r.db.Raw(`SELECT run_count AS runs, success_count AS successes, failure_count AS failures
				FROM task_health WHERE task_name = ?`, r.live).Scan(&health).Error; err != nil {
				t.Fatal(err)
			}
			if next := r.nextPosition(t); next != 5 || health.Successes != 0 {
				t.Fatalf("the hung lane advanced to %d with %d successes: the node was not hung", next, health.Successes)
			}
			contended := health.Runs - health.Successes - health.Failures
			if replicas > 1 && contended == 0 {
				t.Fatalf("no run found the lease held (%+v), so the replicas never contended", health)
			}
			t.Logf("%d replicas, node hung %.1fs: %d failed runs, %d contended; alert inputs %+v",
				replicas, hung, health.Failures, contended, inputs)
		})
	}
}

// Every step at the head asks the node: a chain making no blocks is not a stalled one.
func TestAQuietTronChainPagesNoScannerAlertWhateverTheReplicaCount(t *testing.T) {
	testutil.Budget(t)
	for _, replicas := range []int{1, 3} {
		t.Run(fmt.Sprintf("%d replicas", replicas), func(t *testing.T) {
			r := startTronReplicas(t, replicas, false)
			waitForTaskState(t, r.db, r.live, "succeeded")
			quietFrom := time.Now()
			oldest := 0.0
			for time.Since(quietFrom) < 5*time.Second {
				inputs := r.sample(t)
				if inputs.consecutiveFailures != 0 || inputs.tasksCheckFailed || inputs.ready != 1 {
					t.Fatalf("a quiet chain looks failing: %+v", inputs)
				}
				oldest = max(oldest, inputs.checkpointAge)
				time.Sleep(100 * time.Millisecond)
			}
			if oldest > 2.5 {
				t.Fatalf("no block for %.0fs and fiatless_chain_sync_checkpoint_age_seconds reached %.1f: "+
					"the age follows the chain's blocks, not the scanner's steps", time.Since(quietFrom).Seconds(), oldest)
			}
			if next := r.nextPosition(t); next != 5 {
				t.Fatalf("the head moved: next_position %d", next)
			}
			t.Logf("%d replicas, no block for %.1fs: checkpoint age peaked at %.2fs", replicas,
				time.Since(quietFrom).Seconds(), oldest)
		})
	}
}
