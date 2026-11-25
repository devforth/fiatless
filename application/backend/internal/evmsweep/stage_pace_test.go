package evmsweep

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/tasks"
	"fiatless/pkg/httpclient"
)

// Each stage step moves an item while it has one left, taking step per call; fail makes the next call fail.
type pacedLaneWorker struct {
	stubLaneWorker
	left map[string]int
	runs map[string]int
	step time.Duration
	fail map[string]bool
	// Whether the stage's last run took the node's limiter as background.
	background map[string]bool
}

func (w *pacedLaneWorker) move(ctx context.Context, stage string) error {
	w.runs[stage]++
	if w.background != nil {
		w.background[stage] = httpclient.IsBackground(ctx)
	}
	time.Sleep(w.step)
	if w.fail[stage] {
		w.fail[stage] = false
		markMoved(ctx)
		return errors.New("the item failed")
	}
	if w.left[stage] > 0 {
		w.left[stage]--
		markMoved(ctx)
	}
	return nil
}

func (w *pacedLaneWorker) ReserveNext(ctx context.Context) error { return w.move(ctx, "reserve") }
func (w *pacedLaneWorker) ProcessNext(ctx context.Context) error { return w.move(ctx, "broadcast") }
func (w *pacedLaneWorker) SettleNext(ctx context.Context) error  { return w.move(ctx, "settlement") }

func (w *pacedLaneWorker) TerminaliseExpired(ctx context.Context) error { return w.move(ctx, "expiry") }
func (w *pacedLaneWorker) AdoptLanded(ctx context.Context) error {
	return w.move(ctx, "reconciliation")
}

func (w *pacedLaneWorker) ReleaseUnpreparableSweeps(ctx context.Context) error {
	return w.move(ctx, "unpreparable")
}

// A burst clock that moves step each time it is read, so a burst lasts as many runs on a loaded host as on a quiet one.
func fakeBurstClock(t *testing.T, step time.Duration) {
	t.Helper()
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	burstNow = func() time.Time { return time.Unix(0, now.Add(int64(step))) }
	t.Cleanup(func() { burstNow = time.Now })
}

// As the scheduler runs one tick of a task.
func runTick(task tasks.Task) {
	for {
		err := task.Do(context.Background())
		if (err != nil && !task.AgainAfterFailure) || task.Again == nil || !task.Again() {
			return
		}
	}
}

func pacedTask(t *testing.T, scheduled []tasks.Task, stage string) tasks.Task {
	t.Helper()
	for _, task := range scheduled {
		if strings.HasSuffix(task.Name, "-"+stage) {
			return task
		}
	}
	t.Fatalf("no %s task", stage)
	return tasks.Task{}
}

// R27-SCALE-RESERVE and R27-SCALE-SETTLE: a stage that moved an item runs again at once, the node-reading ones for a
// quarter of their tick, settlement until it moves nothing. At one item a tick, 100,000 items took 11.6 and 34.7 days.
func TestEveryMovingSweepStageRunsAgainAtOnceWithinItsBudget(t *testing.T) {
	poll := 1200 * time.Millisecond // a 400 ms fast tick: a 100 ms burst
	for _, chain := range []string{"evm", "tron", "solana", "xrpl"} {
		t.Run(chain, func(t *testing.T) {
			worker := &pacedLaneWorker{
				left: map[string]int{"reserve": 1000, "broadcast": 1000, "settlement": 40, "expiry": 40,
					"reconciliation": 40, "unpreparable": 40},
				runs: map[string]int{}, fail: map[string]bool{}, step: 5 * time.Millisecond,
			}
			scheduled := sweepTasks(chain, worker, accountLaneTasks(poll))
			if chain == "evm" {
				scheduled = sweepLoopTasks("canonical-evm-sweep-", worker, LaneTaskConfig{PollInterval: poll})
			}
			_, fast := tasks.Pace(poll)
			for _, stage := range []string{"reserve", "broadcast"} {
				task := pacedTask(t, scheduled, stage)
				began := time.Now()
				runTick(task)
				took := time.Since(began)
				// The last run may start just before the budget ends; every item would take 5 s.
				if runs := worker.runs[stage]; runs < 2 || took > 2*fast/burstShareOfTick+100*time.Millisecond {
					t.Fatalf("%s: one tick ran %d items in %s, want more than one and the burst ended near %s",
						stage, runs, took, fast/burstShareOfTick)
				}
				t.Logf("RESULT %s %s: %d items in one tick of %s, %s", chain, stage, worker.runs[stage], fast,
					took.Round(time.Millisecond))
			}
			// The database-only stages: every leg they had, and one run more that found none.
			exits := []string{"settlement"}
			if chain != "evm" {
				exits = append(exits, "expiry", "reconciliation", "unpreparable")
			}
			for _, stage := range exits {
				runTick(pacedTask(t, scheduled, stage))
				if runs := worker.runs[stage]; runs != 41 || worker.left[stage] != 0 {
					t.Fatalf("%s ran %d times and left %d legs, want all 40 moved in one tick",
						stage, runs, worker.left[stage])
				}
			}
			for _, stage := range []string{"session", "planning", "recovery"} {
				if task := pacedTask(t, scheduled, stage); task.Again != nil {
					t.Fatalf("%s runs again at once; it moves no item a run", stage)
				}
			}
		})
	}
}

// Runs step as its lane does, and whether it marked the run moved.
func movedBy(step func(context.Context) error) (bool, error) {
	var moved atomic.Bool
	err := step(context.WithValue(context.Background(), movedKey{}, &moved))
	return moved.Load(), err
}

// One reserve tick takes the planned wallets back to back for a quarter of the tick, where it took one.
func TestOneReserveTickTakesPlannedWalletsBackToBack(t *testing.T) {
	f := newTronSweepFixture(t)
	f.seedTronWallets(t, 1, 300)
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.worker.PlanNext(ctx); err != nil {
		t.Fatal(err)
	}
	queued := func() int64 {
		return f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE blockchain_id = ? AND status = 'queued'`,
			f.blockchainID)
	}
	before := queued()
	// A 1 s tick: a 250 ms burst, 20 ms of it a run (two clock reads).
	fakeBurstClock(t, 10*time.Millisecond)
	runTick(pacedTask(t, f.worker.Tasks(TronSweepTaskConfig{PollInterval: 3 * time.Second}), "reserve"))
	if took := before - queued(); took != 13 {
		t.Fatalf("one reserve tick took %d of %d planned wallets, want the 13 its burst holds back to back", took,
			before)
	}
}

// The chain worker marks a run that broadcast or settled a leg, and no run that found none.
func TestTheChainWorkerMarksTheRunsThatMovedALeg(t *testing.T) {
	t.Parallel()
	f := newTronSweepFixture(t)
	f.sweepToReservation(t)
	if moved, err := movedBy(f.worker.ProcessNext); err != nil || !moved {
		t.Fatalf("a run that broadcast the leg marked itself moved %t (%v)", moved, err)
	}
	if moved, err := movedBy(f.worker.ProcessNext); err != nil || moved {
		t.Fatalf("a run with no leg to broadcast marked itself moved %t (%v)", moved, err)
	}
	hash := f.text(t, `
		SELECT intent.tx_hash FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_leg_executions AS execution ON execution.id = intent.evm_sweep_leg_execution_id
		 WHERE execution.blockchain_id = ? AND execution.status = 'broadcast'`, f.blockchainID)
	f.observeOutcome(t, hash, 0, true)
	if moved, err := movedBy(f.worker.SettleNext); err != nil || !moved {
		t.Fatalf("a run that settled the leg marked itself moved %t (%v)", moved, err)
	}
	if moved, err := movedBy(f.worker.SettleNext); err != nil || moved {
		t.Fatalf("a run with no leg to settle marked itself moved %t (%v)", moved, err)
	}
}

// A step that marks its run moved and then panics ends its burst: the runner recovers the panic and asks Again, so a
// kept mark would run the step again at once, in a loop on an unbudgeted burst.
func TestAStepThatPanicsAfterMarkingItsRunEndsTheBurst(t *testing.T) {
	t.Parallel()
	for _, budget := range []time.Duration{0, time.Hour} {
		task := burst(tasks.Task{Do: func(ctx context.Context) error {
			markMoved(ctx)
			panic("the step broke after it moved its item")
		}}, budget)
		func() {
			defer func() { _ = recover() }()
			_ = task.Do(context.Background())
		}()
		if !task.AgainAfterFailure || task.Again() {
			t.Fatalf("budget %s: a run that panicked after marking itself moved asks to run again", budget)
		}
	}
}

// R28-SCALE-NODE-BUDGET: the reserve and broadcast bursts take the node's limiter as background, so on EVM and Tron,
// whose scanner shares the network's one client with the lanes, a scanner request waits behind at most one of theirs.
func TestTheNodeReadingBurstsGoBehindTheScannerAtTheNodeLimiter(t *testing.T) {
	t.Parallel()
	worker := &pacedLaneWorker{left: map[string]int{}, runs: map[string]int{}, background: map[string]bool{}}
	scheduled := sweepTasks("tron", worker, accountLaneTasks(time.Second))
	for _, stage := range []string{"reserve", "broadcast"} {
		if err := pacedTask(t, scheduled, stage).Do(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !worker.background[stage] {
			t.Fatalf("the %s run took the node's limiter in the foreground, ahead of the scanner", stage)
		}
	}
}

// A failed run ends its burst and the next tick starts a fresh one; a run that moved nothing ends it too.
func TestABurstEndsOnAFailureOrNothingMovedAndTheNextTickStartsAfresh(t *testing.T) {
	worker := &pacedLaneWorker{
		left: map[string]int{"reserve": 1000}, runs: map[string]int{}, fail: map[string]bool{"reserve": true},
		step: time.Millisecond,
	}
	// A 60 ms burst, and ticks further apart than that.
	reserve := pacedTask(t, sweepTasks("tron", worker, accountLaneTasks(720*time.Millisecond)), "reserve")
	runTick(reserve)
	if runs := worker.runs["reserve"]; runs != 1 {
		t.Fatalf("a tick whose first item failed ran %d items, want the burst to end there", runs)
	}
	time.Sleep(150 * time.Millisecond)
	runTick(reserve)
	if runs := worker.runs["reserve"]; runs < 4 {
		t.Fatalf("the tick after a failure ran %d items, want a fresh burst", runs-1)
	}
	worker.left["reserve"], worker.runs["reserve"] = 0, 0
	runTick(reserve)
	if runs := worker.runs["reserve"]; runs != 1 {
		t.Fatalf("a tick with nothing to move ran %d times, want one", runs)
	}
}
