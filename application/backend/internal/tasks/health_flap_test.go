package tasks

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/testutil"
)

func TestTaskHealthCountsFailuresUntilTwoCleanCycles(t *testing.T) {
	runtimeDB := runtimeHandle(t, testutil.NewPostgresDB(t))
	UseHeartbeats(runtimeDB)
	t.Cleanup(func() { UseHeartbeats(nil) })

	const lane = "HealthFlappingLane"
	ctx := context.Background()
	fail := recurring(lane, time.Minute, func(context.Context) error {
		return errors.New("node refused the request")
	})
	pass := recurring(lane, time.Minute, func(context.Context) error { return nil })
	count := func() int {
		t.Helper()
		row, found := readHealth(t, runtimeDB, lane)
		if !found {
			t.Fatal("no heartbeat row")
		}
		return row.ConsecutiveFailures
	}

	for step, outcome := range []Task{fail, pass, fail, pass, fail} {
		runTask(ctx, outcome)
		if got, want := count(), step/2+1; got != want {
			t.Fatalf("alternating lane after step %d: consecutive_failures = %d, want %d", step, got, want)
		}
	}

	runTask(ctx, pass)
	if got := count(); got != 3 {
		t.Fatalf("one success cleared the count: %d", got)
	}
	runTask(ctx, pass)
	if got := count(); got != 0 {
		t.Fatalf("two clean cycles did not clear the count: %d", got)
	}

	runTask(ctx, fail)
	runTask(ctx, pass)
	if got := count(); got != 1 {
		t.Fatalf("isolated failure then one success: %d", got)
	}
	runTask(ctx, pass)
	if got := count(); got != 0 {
		t.Fatalf("isolated failure then two clean cycles: %d", got)
	}
}
