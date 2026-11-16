package tasks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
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
	StampedTogether     bool    `gorm:"column:stamped_together"`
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

// The runtime role, not the schema owner: only it proves the deployed role may write the table.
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

// Postgres text refuses invalid UTF-8 and NUL; a refused write leaves the failing lane reading 'running'.
func TestTaskHealthRecordsAFailureWhateverBytesItsMessageHolds(t *testing.T) {
	runtimeDB := runtimeHandle(t, testutil.NewPostgresDB(t))
	UseHeartbeats(runtimeDB)
	t.Cleanup(func() { UseHeartbeats(nil) })

	for _, test := range []struct{ lane, message, want string }{
		{"HealthCutInsideARuneLane", "x" + strings.Repeat("é", 1500), "x" + strings.Repeat("é", 999) + "… (truncated)"},
		{"HealthCutTwoBytesIntoARuneLane", strings.Repeat("€", 1000), strings.Repeat("€", 666) + "… (truncated)"},
		{"HealthCutOnARuneStartLane", strings.Repeat("a", 2001), strings.Repeat("a", 2000) + "… (truncated)"},
		{"HealthInvalidByteLane", "malformed v \"\xff\"", "malformed v \"\uFFFD\""},
		{"HealthNULByteLane", "node said \x00 here", "node said \uFFFD here"},
	} {
		runTask(context.Background(), recurring(test.lane, time.Minute, func(context.Context) error {
			return errors.New(test.message)
		}))
		row, found := readHealth(t, runtimeDB, test.lane)
		if !found || row.State != "failed" || row.FailureCount != 1 || row.LastError == nil {
			t.Fatalf("%s: the failure was not recorded: %+v (found=%v)", test.lane, row, found)
		}
		if *row.LastError != test.want {
			t.Fatalf("%s: last_error = %q, want %q", test.lane, *row.LastError, test.want)
		}
	}
}

func TestTaskHealthOpensARowItsOwnConstraintsAccept(t *testing.T) {
	runtimeDB := runtimeHandle(t, testutil.NewPostgresDB(t))
	UseHeartbeats(runtimeDB)
	t.Cleanup(func() { UseHeartbeats(nil) })

	// Only a lane's first cycle INSERTs, so open many lanes once rather than cycle one.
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

func TestALaneBehindItsWorkRunsAgainAtOnce(t *testing.T) {
	runtimeDB := runtimeHandle(t, testutil.NewPostgresDB(t))
	UseHeartbeats(runtimeDB)
	t.Cleanup(func() { UseHeartbeats(nil) })

	const lane = "HealthCatchUpLane"
	var deadlines []time.Time
	failOn := 0
	task := recurring(lane, time.Hour, func(ctx context.Context) error {
		deadline, _ := ctx.Deadline()
		deadlines = append(deadlines, deadline)
		time.Sleep(5 * time.Millisecond)
		if len(deadlines) == failOn {
			return errors.New("node refused the request")
		}
		return nil
	})
	task.Again = func() bool { return len(deadlines) < 4 }

	runTask(context.Background(), task)
	if len(deadlines) != 4 {
		t.Fatalf("a lane that asked to run again ran %d times in one cycle, want 4", len(deadlines))
	}
	for index := 1; index < len(deadlines); index++ {
		if !deadlines[index].After(deadlines[index-1]) {
			t.Fatalf("run %d shared an earlier run's timeout: %v", index, deadlines)
		}
	}
	row, found := readHealth(t, runtimeDB, lane)
	if !found || row.RunCount != 4 || row.SuccessCount != 4 || row.State != "succeeded" {
		t.Fatalf("each run must record its own heartbeat: %+v (found=%v)", row, found)
	}

	deadlines, failOn = nil, 2
	runTask(context.Background(), task)
	if len(deadlines) != 2 {
		t.Fatalf("a failed run was followed at once by another: %d runs, want 2", len(deadlines))
	}

	// A lane that sets its failed items aside asks again after a failed run, and the failure is still recorded.
	deadlines, task.AgainAfterFailure = nil, true
	runTask(context.Background(), task)
	if row, _ := readHealth(t, runtimeDB, lane); len(deadlines) != 4 || row.ConsecutiveFailures != 0 ||
		row.FailureCount != 2 || row.LastError == nil || *row.LastError != "node refused the request" {
		t.Fatalf("a lane asking again after a failure ran %d times: %+v", len(deadlines), row)
	}
}
