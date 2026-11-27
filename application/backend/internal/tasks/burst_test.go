package tasks

import (
	"context"
	"testing"
	"time"
)

// A step that marks its run moved and then panics ends its burst: the runner recovers the panic and asks Again, so a
// kept mark would run the step again at once, in a loop on an unbudgeted burst.
func TestAStepThatPanicsAfterMarkingItsRunEndsTheBurst(t *testing.T) {
	t.Parallel()
	for _, budget := range []time.Duration{0, time.Hour} {
		task := Burst(Task{Do: func(ctx context.Context) error {
			MarkMoved(ctx)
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

// A burst's runs share one memo; the next burst starts a fresh one, and a context outside any burst carries none.
func TestABurstsRunsShareOneMemoAndTheNextBurstStartsAfresh(t *testing.T) {
	t.Parallel()
	if BurstMemo(context.Background()) != nil {
		t.Fatal("a context outside any burst carries a memo")
	}
	runs := 0
	task := Burst(Task{Do: func(ctx context.Context) error {
		runs++
		if _, seen := BurstMemo(ctx).LoadOrStore("network", true); seen != (runs == 2) {
			t.Fatalf("run %d saw the memo's entry %t", runs, seen)
		}
		if runs == 1 {
			MarkMoved(ctx)
		}
		return nil
	}}, 0)
	for task.Do(context.Background()) == nil && task.Again() {
	}
	runs = 0
	if err := task.Do(context.Background()); err != nil {
		t.Fatal(err)
	}
}
