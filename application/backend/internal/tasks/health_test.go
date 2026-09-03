package tasks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start shared postgres: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// healthRow is what an operator and /readyz both read.
type healthRow struct {
	State               string  `gorm:"column:state"`
	CycleDelaySeconds   int     `gorm:"column:cycle_delay_seconds"`
	TimeoutSeconds      int     `gorm:"column:timeout_seconds"`
	RunCount            int64   `gorm:"column:run_count"`
	SuccessCount        int64   `gorm:"column:success_count"`
	FailureCount        int64   `gorm:"column:failure_count"`
	ConsecutiveFailures int     `gorm:"column:consecutive_failures"`
	LastError           *string `gorm:"column:last_error"`
	HasSuccess          bool    `gorm:"column:has_success"`
	HasFailure          bool    `gorm:"column:has_failure"`
	// StampedTogether is the guard on the writer's own clock discipline; see
	// TestTaskHealthOpensARowItsOwnConstraintsAccept.
	StampedTogether bool `gorm:"column:stamped_together"`
}

func readHealth(t *testing.T, db *gorm.DB, name string) (healthRow, bool) {
	t.Helper()
	var rows []healthRow
	if err := db.Raw(`
		SELECT state, cycle_delay_seconds, timeout_seconds, run_count, success_count,
		       failure_count, consecutive_failures, last_error,
		       last_success_at IS NOT NULL AS has_success,
		       last_failure_at IS NOT NULL AS has_failure,
		       (last_started_at = created_at AND updated_at >= created_at) AS stamped_together
		  FROM task_health WHERE task_name = ?
	`, name).Scan(&rows).Error; err != nil {
		t.Fatalf("read task health for %s: %v", name, err)
	}
	if len(rows) == 0 {
		return healthRow{}, false
	}
	return rows[0], true
}

// runtimeHandle is the connection the application actually uses. Recording a
// heartbeat as the schema owner would prove nothing about whether the deployed
// role may write this table.
func runtimeHandle(t *testing.T, ownerDB *gorm.DB) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(
		postgres.Open(testutil.PostgresRoleDSN(t, ownerDB, testutil.PostgresRuntimeRole)),
		&gorm.Config{},
	)
	if err != nil {
		t.Fatalf("open runtime database: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func recurring(name string, cycle time.Duration, do TaskFunc) Task {
	return Task{Name: name, Timeout: 10 * time.Second, CycleDelay: &cycle, Do: do}
}

// TestTaskHealthRecordsWhatTheRunnerDid drives the real runner — the same
// function gocron calls — and reads back what an operator would see. Every
// assertion is about a fact that used to exist only in a log line.
func TestTaskHealthRecordsWhatTheRunnerDid(t *testing.T) {
	ownerDB := testutil.NewPostgresDB(t)
	runtimeDB := runtimeHandle(t, ownerDB)
	UseHeartbeats(runtimeDB)
	t.Cleanup(func() { UseHeartbeats(nil) })

	const lane = "HealthFixtureLane"
	ctx := context.Background()

	runTask(ctx, recurring(lane, time.Minute, func(context.Context) error { return nil }))
	row, found := readHealth(t, runtimeDB, lane)
	if !found {
		t.Fatal("a successful cycle recorded no heartbeat at all")
	}
	if row.State != "succeeded" || !row.HasSuccess || row.SuccessCount != 1 || row.RunCount != 1 {
		t.Fatalf("after one success: %+v", row)
	}
	if row.CycleDelaySeconds != 60 || row.TimeoutSeconds != 10 {
		t.Fatalf("lane cadence not recorded, so no staleness budget can be derived: %+v", row)
	}

	// Two failures in a row. The count is what alerting pages on, and the
	// message is the only evidence of WHY outside the log stream.
	for range 2 {
		runTask(ctx, recurring(lane, time.Minute, func(context.Context) error {
			return errors.New("node refused the request")
		}))
	}
	row, _ = readHealth(t, runtimeDB, lane)
	if row.State != "failed" || row.ConsecutiveFailures != 2 || row.FailureCount != 2 {
		t.Fatalf("after two failures: %+v", row)
	}
	if row.LastError == nil || *row.LastError != "node refused the request" {
		t.Fatalf("failure evidence = %v", row.LastError)
	}
	if !row.HasFailure {
		t.Fatal("a failed cycle recorded no failure timestamp")
	}

	// A panic is the outcome least likely to have anything else recording it,
	// and leaving the row in 'running' would read as a process that died.
	runTask(ctx, recurring(lane, time.Minute, func(context.Context) error {
		panic("provider client exploded")
	}))
	row, _ = readHealth(t, runtimeDB, lane)
	if row.State != "failed" || row.ConsecutiveFailures != 3 {
		t.Fatalf("a panicking cycle did not close the row as failed: %+v", row)
	}
	if row.LastError == nil || *row.LastError == "" {
		t.Fatal("a panicking cycle recorded no message")
	}

	// Two clean cycles in a row clear the streak; one does not, or a lane
	// alternating pass and fail would never page (see
	// TestTaskHealthCountsFailuresUntilTwoCleanCycles). A lane that recovered
	// still stops paging on its second clean cycle.
	runTask(ctx, recurring(lane, time.Minute, func(context.Context) error { return nil }))
	row, _ = readHealth(t, runtimeDB, lane)
	if row.State != "succeeded" || row.ConsecutiveFailures != 3 {
		t.Fatalf("one success after a streak should keep the count: %+v", row)
	}
	runTask(ctx, recurring(lane, time.Minute, func(context.Context) error { return nil }))
	row, _ = readHealth(t, runtimeDB, lane)
	if row.State != "succeeded" || row.ConsecutiveFailures != 0 {
		t.Fatalf("two clean cycles did not clear the failure streak: %+v", row)
	}

	// Survives the process. The point of the table is that the first question
	// after a crash — "was this lane healthy before?" — has an answer.
	restarted, err := gorm.Open(
		postgres.Open(testutil.PostgresRoleDSN(t, ownerDB, testutil.PostgresRuntimeRole)),
		&gorm.Config{},
	)
	if err != nil {
		t.Fatalf("reconnect as a restarted process: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := restarted.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	after, found := readHealth(t, restarted, lane)
	if !found || after.RunCount != row.RunCount || after.State != row.State {
		t.Fatalf("health did not survive a reconnect: before %+v, after %+v (found=%v)", row, after, found)
	}
}

// TestTaskHealthOpensARowItsOwnConstraintsAccept pins the writer's clock
// discipline.
//
// clock_timestamp() advances DURING a statement. The opening INSERT names the
// timestamp three times and the VALUES list evaluates last_started_at before
// created_at, so under load it produced last_started_at < created_at and
// ck_task_health_clock refused the whole heartbeat — after which every later
// outcome broke ck_task_health_counts too, and the lane looked permanently
// dead to /readyz while running perfectly. Requiring the stamps to be equal is
// the deterministic form of "one statement, one instant".
func TestTaskHealthOpensARowItsOwnConstraintsAccept(t *testing.T) {
	runtimeDB := runtimeHandle(t, testutil.NewPostgresDB(t))
	UseHeartbeats(runtimeDB)
	t.Cleanup(func() { UseHeartbeats(nil) })

	// Only a lane's FIRST cycle takes the INSERT branch, so the sample is many
	// lanes opened once, not one lane cycled many times. Under clock_timestamp()
	// each opening is a coin flip on a microsecond boundary; 40 of them is not.
	for lane := range 40 {
		name := fmt.Sprintf("HealthClockLane-%02d", lane)
		runTask(context.Background(), recurring(name, time.Minute,
			func(context.Context) error { return nil }))

		row, found := readHealth(t, runtimeDB, name)
		if !found {
			t.Fatalf("%s: no heartbeat row; the opening INSERT was refused outright", name)
		}
		if !row.StampedTogether {
			t.Fatalf("%s: the opening INSERT stamped last_started_at and created_at at "+
				"different instants; ck_task_health_clock refuses that row, and a refused "+
				"heartbeat reads as a dead lane", name)
		}
	}

	// And the counts survive repetition: a refused opening would also make every
	// later outcome break ck_task_health_counts.
	const cycled = "HealthClockCycledLane"
	for range 5 {
		runTask(context.Background(), recurring(cycled, time.Minute,
			func(context.Context) error { return nil }))
	}
	row, _ := readHealth(t, runtimeDB, cycled)
	if row.RunCount != 5 || row.SuccessCount != 5 {
		t.Fatalf("cycles were lost: %+v", row)
	}
}

// TestOneShotTasksAreNotRecorded is the containment on table growth.
// CreateWalletBackfillTask names a one-shot job per wallet ADDRESS, so
// recording those would leave one permanent row per wallet the deployment ever
// issued, and spend the scrape's bounded series budget on them.
func TestOneShotTasksAreNotRecorded(t *testing.T) {
	runtimeDB := runtimeHandle(t, testutil.NewPostgresDB(t))
	UseHeartbeats(runtimeDB)
	t.Cleanup(func() { UseHeartbeats(nil) })

	const backfill = "WalletBackfill-11155111-0xabc"
	var ran bool
	runTask(context.Background(), Task{
		Name:    backfill,
		Timeout: 10 * time.Second,
		Do:      func(context.Context) error { ran = true; return nil },
	})
	if !ran {
		t.Fatal("the one-shot task never ran, so this proves nothing")
	}
	if _, found := readHealth(t, runtimeDB, backfill); found {
		t.Fatal("a one-shot per-wallet job opened a durable health row")
	}
}
