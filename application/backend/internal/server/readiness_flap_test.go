package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
)

const (
	flappingLaneTaskName = "FlappingLane"
	isolatedLaneTaskName = "IsolatedFailureLane"
)

// TestReadinessFlappingLane pins the failure rule end to end, through the real
// runner and the real probe: a lane alternating pass and fail is un-ready once
// it has failed three cycles without two clean cycles in a row, and a lane
// with one isolated failure stays ready.
func TestReadinessFlappingLane(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	t.Run("a lane alternating pass and fail goes un-ready", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router, scheduler := readinessFixture(t, runtimeDB)

		var runs atomic.Int64
		cycle := time.Second
		if err := tasks.Schedule(scheduler, tasks.Task{
			Name:       flappingLaneTaskName,
			Timeout:    5 * time.Second,
			CycleDelay: &cycle,
			Do: func(context.Context) error {
				if runs.Add(1)%2 == 1 {
					return errors.New("node refused the request")
				}
				return nil
			},
		}); err != nil {
			t.Fatalf("schedule flapping lane: %v", err)
		}
		waitForConsecutiveFailures(t, runtimeDB, flappingLaneTaskName, consecutiveFailureBudget)

		report, code := getReadiness(t, router)
		if code != http.StatusServiceUnavailable || report.Status != readinessDegraded {
			t.Fatalf("a replica whose lane fails every other cycle still accepted traffic: %d %+v", code, report)
		}
		detail := checkDetail(report, "tasks")
		if !strings.Contains(detail, flappingLaneTaskName) || !strings.Contains(detail, "two clean cycles") {
			t.Fatalf("degraded answer does not name the flapping lane and the rule: %q", detail)
		}
	})

	t.Run("a lane with one isolated failure stays ready", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router, scheduler := readinessFixture(t, runtimeDB)

		var runs atomic.Int64
		cycle := time.Second
		if err := tasks.Schedule(scheduler, tasks.Task{
			Name:       isolatedLaneTaskName,
			Timeout:    5 * time.Second,
			CycleDelay: &cycle,
			Do: func(context.Context) error {
				if runs.Add(1) == 1 {
					return errors.New("node refused the request once")
				}
				return nil
			},
		}); err != nil {
			t.Fatalf("schedule isolated-failure lane: %v", err)
		}
		waitForRunCount(t, runtimeDB, isolatedLaneTaskName, 3)

		report, code := getReadiness(t, router)
		if code != http.StatusOK || report.Status != readinessReady {
			t.Fatalf("one isolated failure took the replica out of rotation: %d %+v", code, report)
		}
	})
}

func waitForRunCount(t *testing.T, db *gorm.DB, name string, want int64) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var runs int64
		err := db.Raw(`SELECT run_count FROM task_health WHERE task_name = ?`, name).Scan(&runs).Error
		if err == nil && runs >= want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("task %s never reached %d runs", name, want)
}

// TestMostlyFailingLaneIsNamedEvenWhenTheStreakRuleCannotSeeIt.
//
// The case that produced this: canonical-tron-sweep-reserve failed 676 times
// and succeeded 118 with consecutive_failures = 0 the whole time, because a
// worker that finds no work SUCCEEDS and any success resets the streak. The
// rule TestReadinessFlappingLane pins is correct and still could not see it,
// and /readyz said "heart-beating" while the lane raised `permission denied`
// every ten seconds.
func TestMostlyFailingLaneIsNamedEvenWhenTheStreakRuleCannotSeeIt(t *testing.T) {
	age := func(seconds float64) *float64 { return &seconds }
	base := taskHealthRow{CycleDelaySeconds: 10, TimeoutSeconds: 30}

	for _, probe := range []struct {
		name string
		row  taskHealthRow
		want bool
	}{
		{
			name: "the sweep lane's real shape: failing most runs, right now",
			row:  taskHealthRow{CycleDelaySeconds: 10, TimeoutSeconds: 30, FailureCount: 676, SuccessCount: 118, FailureAgeSeconds: age(5)},
			want: true,
		},
		{
			name: "a healthy lane that has never failed",
			row:  base,
			want: false,
		},
		{
			name: "one transient blip against a long healthy history is not named",
			row:  taskHealthRow{CycleDelaySeconds: 10, TimeoutSeconds: 30, FailureCount: 3, SuccessCount: 4000, FailureAgeSeconds: age(5)},
			want: false,
		},
		{
			name: "an old outage the lane recovered from is not named forever",
			row:  taskHealthRow{CycleDelaySeconds: 10, TimeoutSeconds: 30, FailureCount: 676, SuccessCount: 118, FailureAgeSeconds: age(86400)},
			want: false,
		},
		{
			name: "exactly even is not 'more often than', so it stays quiet",
			row:  taskHealthRow{CycleDelaySeconds: 10, TimeoutSeconds: 30, FailureCount: 50, SuccessCount: 50, FailureAgeSeconds: age(5)},
			want: false,
		},
	} {
		if got := mostlyFailing(probe.row); got != probe.want {
			t.Errorf("%s: mostlyFailing = %v, want %v", probe.name, got, probe.want)
		}
	}
}
