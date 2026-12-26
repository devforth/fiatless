package tasks

import (
	"context"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
)

// A lane whose run lasts most of its cycle starts again a cycle after its last start, not after its last end.
func TestALaneRunsACycleAfterItsLastStart(t *testing.T) {
	t.Parallel()
	scheduler, err := gocron.NewScheduler()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scheduler.Shutdown() })
	const cycle, run = 500 * time.Millisecond, 350 * time.Millisecond
	starts := make(chan time.Time, 100)
	if err := Schedule(scheduler, nil, recurring("long-lane", cycle, func(context.Context) error {
		starts <- time.Now()
		time.Sleep(run)
		return nil
	})); err != nil {
		t.Fatal(err)
	}
	scheduler.Start()
	last, closest := <-starts, time.Hour
	for range 5 {
		next := <-starts
		last, closest = next, min(closest, next.Sub(last))
	}
	// A busy host may skip a start, so the closest pair decides.
	if closest >= cycle+run-100*time.Millisecond {
		t.Fatalf("the closest starts of a %s lane whose run lasts %s are %s apart: it waits its cycle out after each run",
			cycle, run, closest)
	}
}
