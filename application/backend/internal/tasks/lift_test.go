package tasks

import (
	"context"
	"errors"
	"testing"
	"time"
)

func doneWithin(ctx context.Context, wait time.Duration) bool {
	select {
	case <-ctx.Done():
		return true
	case <-time.After(wait):
		return false
	}
}

// A lifted context outlives its run's deadline, yet stops on a cancellation of the run and on the task's
// shutdown, whether that comes before the run's deadline or after it.
func TestALiftedContextEndsOnTheShutdownEvenAfterTheRunsDeadline(t *testing.T) {
	for _, after := range []bool{false, true} {
		shutdown, stop := context.WithCancel(context.Background())
		run, cancelRun := RunContext(shutdown, 50*time.Millisecond)
		lifted, release := Lift(run, time.Now().Add(time.Hour))
		if after {
			<-run.Done()
			if doneWithin(lifted, 100*time.Millisecond) {
				t.Fatalf("the lifted context ended with the run's deadline: %v", lifted.Err())
			}
		}
		stop()
		if !doneWithin(lifted, time.Second) || !errors.Is(lifted.Err(), context.Canceled) {
			t.Fatalf("a shutdown (after the run's deadline: %t) left the lifted context running: %v", after, lifted.Err())
		}
		release()
		cancelRun()
	}

	run, cancelRun := context.WithCancel(context.Background())
	lifted, release := Lift(run, time.Now().Add(time.Hour))
	defer release()
	cancelRun()
	if !doneWithin(lifted, time.Second) {
		t.Fatal("a cancelled run left a context with no task shutdown running")
	}
}
