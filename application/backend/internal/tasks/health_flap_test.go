package tasks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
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

// Replicas share the row: a run that found the lease held must not count as a clean cycle or a failed one.
func TestAContendedRunNeitherClearsNorExtendsTheFailureStreak(t *testing.T) {
	runtimeDB := runtimeHandle(t, testutil.NewPostgresDB(t))
	UseHeartbeats(runtimeDB)
	t.Cleanup(func() { UseHeartbeats(nil) })

	const lane = "HealthContendedLane"
	ctx := context.Background()
	fail := recurring(lane, time.Minute, func(context.Context) error {
		return errors.New("node refused the request")
	})
	pass := recurring(lane, time.Minute, func(context.Context) error { return nil })
	contended := recurring(lane, time.Minute, func(context.Context) error {
		return fmt.Errorf("%w: canonical live scanner lease is unavailable", ErrContended)
	})
	read := func() (healthRow, time.Time) {
		t.Helper()
		row, found := readHealth(t, runtimeDB, lane)
		if !found {
			t.Fatal("no heartbeat row")
		}
		var updated time.Time
		if err := runtimeDB.Raw(`SELECT updated_at FROM task_health WHERE task_name = ?`, lane).
			Row().Scan(&updated); err != nil {
			t.Fatal(err)
		}
		return row, updated
	}

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	runTask(ctx, contended)
	if !strings.Contains(logs.String(), "task contended") || strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("a contended run was logged as a failure:\n%s", logs.String())
	}
	if row, _ := read(); row.State != "running" || row.RunCount != 1 || row.SuccessCount != 0 || row.FailureCount != 0 {
		t.Fatalf("a lane whose only run was contended has an outcome: %+v", row)
	}

	// A failing holder, and the other replicas' runs while it holds the lease.
	for step, outcome := range []Task{fail, contended, contended, fail, contended, contended, contended, fail} {
		_, before := read()
		runTask(ctx, outcome)
		row, after := read()
		if !after.After(before) {
			t.Fatalf("step %d recorded no heartbeat", step)
		}
		if row.State != "failed" {
			t.Fatalf("step %d: state %q, want the holder's failure", step, row.State)
		}
	}
	row, _ := read()
	if row.ConsecutiveFailures != 3 || row.FailureCount != 3 || row.SuccessCount != 0 || row.RunCount != 9 {
		t.Fatalf("contended runs moved the streak: %+v", row)
	}

	// A healthy holder: contended runs between its clean cycles neither fail it nor keep the streak open.
	for _, outcome := range []Task{pass, contended, contended, pass, contended} {
		runTask(ctx, outcome)
	}
	row, _ = read()
	if row.ConsecutiveFailures != 0 || row.FailureCount != 3 || row.SuccessCount != 2 || row.State != "succeeded" {
		t.Fatalf("a healthy holder behind contended runs: %+v", row)
	}
}
