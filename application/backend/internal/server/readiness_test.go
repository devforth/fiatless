package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/gorilla/mux"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	schemahead "fiatless"
	"fiatless/internal/app"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
)

// moneyLaneTaskName stands in for a scanner: a recurring task, scheduled and
// started through the real gocron path, whose heartbeat is the only evidence
// the process has that the lane is alive.
const (
	moneyLaneTaskName   = "ReadinessMoneyLane"
	failingLaneTaskName = "ReadinessFailingLane"
	wedgedLaneTaskName  = "ReadinessWedgedLane"
	// Shaped like the real thing: CreateWalletBackfillTask names a one-shot
	// job per wallet address.
	backfillTaskName = "WalletBackfill-readiness-fixture"
)

// TestReadinessAnswersFromRealState is the whole point of this surface.
//
// Each subtest gets its own migrated database, wires the probe exactly the way
// NewRouter does (newReadinessProbe over an app.App), and drives /readyz
// through the registered route rather than calling the checks directly.
func TestReadinessAnswersFromRealState(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	t.Run("a heart-beating money lane is ready", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router, _ := readinessFixture(t, runtimeDB)

		report, code := getReadiness(t, router)
		if code != http.StatusOK || report.Status != readinessReady {
			t.Fatalf("readiness = %d %+v, want 200 ready", code, report)
		}
		if detail := checkDetail(report, "tasks"); !strings.Contains(detail, "heart-beating") {
			t.Fatalf("tasks check did not report the live topology: %q", detail)
		}
		if detail := checkDetail(report, "schema"); !strings.Contains(detail, "required capabilities present") {
			t.Fatalf("schema check did not report the capabilities: %q", detail)
		}
		// The lane inventory is reported even when it is empty: "no chain is
		// enabled" and "the check did not run" must never look the same.
		if detail := checkDetail(report, "money_lanes"); !strings.Contains(detail, "no chain is enabled") {
			t.Fatalf("money_lanes check did not report the lane inventory: %q", detail)
		}
	})

	// The Done-when condition: a money lane stops heart-beating and this
	// process must stop accepting traffic. The row under test was written by
	// the real task runner, not by the test.
	t.Run("a money lane that stops heart-beating goes un-ready", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router, _ := readinessFixture(t, runtimeDB)

		if report, code := getReadiness(t, router); report.Status != readinessReady {
			t.Fatalf("fixture was not ready before the lane stopped: %d %+v", code, report)
		}
		// Move the whole row back in time, which is what "the task stopped
		// running ten minutes ago" looks like from the database. Every column
		// shifts together so the migration's clock CHECKs still hold — a
		// partial shift would be refused and the test would pass for the wrong
		// reason.
		if err := runtimeDB.Exec(`
			UPDATE task_health
			   SET created_at = created_at - interval '10 minutes',
			       updated_at = updated_at - interval '10 minutes',
			       last_started_at = last_started_at - interval '10 minutes',
			       last_success_at = last_success_at - interval '10 minutes'
			 WHERE task_name = ?
		`, moneyLaneTaskName).Error; err != nil {
			t.Fatalf("age the lane heartbeat: %v", err)
		}

		report, code := getReadiness(t, router)
		if code != http.StatusServiceUnavailable {
			t.Fatalf("a replica whose money lane stopped still accepted traffic: %d %+v", code, report)
		}
		if report.Status != readinessDegraded {
			t.Fatalf("status = %q, want %q", report.Status, readinessDegraded)
		}
		detail := checkDetail(report, "tasks")
		if !strings.Contains(detail, moneyLaneTaskName) || !strings.Contains(detail, "last heartbeat") {
			t.Fatalf("degraded answer does not name the dead lane: %q", detail)
		}
	})

	t.Run("a scheduled lane with no heartbeat yet is starting", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		runtimeDB := openRuntimeDatabase(t, ownerDB)
		router, _ := readinessFixture(t, runtimeDB)

		// A scheduled job with no row yet is a lane that has not completed a
		// first cycle. That is 'starting', not 'degraded': nothing is wrong,
		// and the distinction is what stops an operator being paged for every
		// rollout. The delete runs as the schema owner because the runtime role
		// deliberately has no DELETE on this table — a lane may not erase its
		// own health record.
		if err := ownerDB.Exec(
			`DELETE FROM task_health WHERE task_name = ?`, moneyLaneTaskName,
		).Error; err != nil {
			t.Fatalf("clear heartbeat: %v", err)
		}

		report, code := getReadiness(t, router)
		if code != http.StatusServiceUnavailable {
			t.Fatalf("a process whose lane never ran accepted traffic: %d %+v", code, report)
		}
		if report.Status != readinessStarting {
			t.Fatalf("status = %q, want %q (detail %q)",
				report.Status, readinessStarting, checkDetail(report, "tasks"))
		}
	})

	// The old probe read one early view and nothing newer, so a deployment that
	// had stopped upgrading long ago still passed it. This proves the probe reaches
	// the newest contract in the tree rather than the oldest.
	t.Run("a schema missing a late capability is not ready", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		runtimeDB := openRuntimeDatabase(t, ownerDB)
		router, _ := readinessFixture(t, runtimeDB)

		if err := ownerDB.Exec("DROP TABLE public.task_health").Error; err != nil {
			t.Fatalf("remove the newest schema capability: %v", err)
		}

		report, code := getReadiness(t, router)
		if code != http.StatusServiceUnavailable || report.Status != readinessDegraded {
			t.Fatalf("readiness accepted a stale schema: %d %+v", code, report)
		}
		if detail := checkDetail(report, "schema"); !strings.Contains(detail, "persistent task health") {
			t.Fatalf("schema check did not name the missing capability: %q", detail)
		}
	})

	// A lane can heart-beat perfectly and do no work at all: freshness alone
	// calls a task that fails every single cycle healthy.
	t.Run("a lane that fails every cycle goes un-ready", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router, scheduler := readinessFixture(t, runtimeDB)

		cycle := time.Second
		if err := tasks.Schedule(scheduler, tasks.Task{
			Name:       failingLaneTaskName,
			Timeout:    5 * time.Second,
			CycleDelay: &cycle,
			Do:         func(context.Context) error { return errors.New("node refused the request") },
		}); err != nil {
			t.Fatalf("schedule failing lane: %v", err)
		}
		waitForConsecutiveFailures(t, runtimeDB, failingLaneTaskName, consecutiveFailureBudget)

		report, code := getReadiness(t, router)
		if code != http.StatusServiceUnavailable || report.Status != readinessDegraded {
			t.Fatalf("a replica whose lane fails every cycle still accepted traffic: %d %+v", code, report)
		}
		detail := checkDetail(report, "tasks")
		if !strings.Contains(detail, failingLaneTaskName) || !strings.Contains(detail, "cycles in a row") {
			t.Fatalf("degraded answer does not name the failing lane: %q", detail)
		}
		// /readyz is unauthenticated — only /api/v1 is gated. A provider error
		// routinely contains the node endpoint, and a node endpoint routinely
		// contains an API key in its path, so the reason stays in the database
		// and the log.
		if body := reportBody(t, router); strings.Contains(body, "node refused the request") {
			t.Fatalf("the unauthenticated readiness body echoed provider error text: %s", body)
		}
	})

	// The lease-health signal. A row left in 'running' past its own timeout is
	// what a process that died mid-cycle leaves behind, and it is invisible to
	// both freshness and the failure count.
	t.Run("a lane wedged past its own timeout is un-ready", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router, scheduler := readinessFixture(t, runtimeDB)

		release := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

		cycle := time.Minute
		if err := tasks.Schedule(scheduler, tasks.Task{
			Name:       wedgedLaneTaskName,
			Timeout:    10 * time.Second,
			CycleDelay: &cycle,
			Do:         func(context.Context) error { <-release; return nil },
		}); err != nil {
			t.Fatalf("schedule wedged lane: %v", err)
		}
		waitForTaskState(t, runtimeDB, wedgedLaneTaskName, "running")

		// The row is genuinely mid-run, written by the real runner; only the
		// clock is moved, and every column moves together so the migration's
		// CHECKs still hold.
		if err := runtimeDB.Exec(`
			UPDATE task_health
			   SET created_at = created_at - interval '10 minutes',
			       updated_at = updated_at - interval '10 minutes',
			       last_started_at = last_started_at - interval '10 minutes'
			 WHERE task_name = ?
		`, wedgedLaneTaskName).Error; err != nil {
			t.Fatalf("age the wedged run: %v", err)
		}

		report, code := getReadiness(t, router)
		if code != http.StatusServiceUnavailable || report.Status != readinessDegraded {
			t.Fatalf("a replica with a wedged lane still accepted traffic: %d %+v", code, report)
		}
		detail := checkDetail(report, "tasks")
		if !strings.Contains(detail, wedgedLaneTaskName) || !strings.Contains(detail, "past its 10s timeout") {
			t.Fatalf("degraded answer does not name the wedged run: %q", detail)
		}
		releaseOnce.Do(func() { close(release) })
	})

	// Creating a wallet schedules a one-shot backfill job. Judging it as part
	// of the lane topology would 503 the replica for the duration of every
	// wallet creation, and would give task_health one permanent row per wallet
	// address the deployment ever issued.
	t.Run("an in-flight wallet backfill neither un-readies nor is recorded", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router, scheduler := readinessFixture(t, runtimeDB)

		started, release := make(chan struct{}), make(chan struct{})
		var startOnce, releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

		if err := tasks.Schedule(scheduler, tasks.Task{
			Name:    backfillTaskName,
			Timeout: 30 * time.Second,
			Do: func(context.Context) error {
				startOnce.Do(func() { close(started) })
				<-release
				return nil
			},
		}); err != nil {
			t.Fatalf("schedule wallet backfill: %v", err)
		}
		select {
		case <-started:
		case <-time.After(20 * time.Second):
			t.Fatal("wallet backfill never started; the assertions below would be vacuous")
		}

		report, code := getReadiness(t, router)
		if code != http.StatusOK || report.Status != readinessReady {
			t.Fatalf("an in-flight wallet backfill took the replica out of rotation: %d %+v", code, report)
		}
		var recorded int64
		if err := runtimeDB.Raw(
			`SELECT count(*) FROM task_health WHERE task_name = ?`, backfillTaskName,
		).Scan(&recorded).Error; err != nil {
			t.Fatalf("count backfill health rows: %v", err)
		}
		if recorded != 0 {
			t.Fatalf("a one-shot per-wallet job opened %d durable health row(s); "+
				"that is one row per wallet address, forever", recorded)
		}
		releaseOnce.Do(func() { close(release) })
	})

	// A halt is an operator state with its own runbook, not a reason to take
	// every replica out of rotation: that takes the API down without moving the
	// frozen chain forward. It must still be visible in the answer.
	t.Run("a halted scanner is reported without withholding traffic", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		seedHaltedCheckpoint(t, ownerDB)
		runtimeDB := openRuntimeDatabase(t, ownerDB)
		router, _ := readinessFixture(t, runtimeDB)

		report, code := getReadiness(t, router)
		if code != http.StatusOK || report.Status != readinessReady {
			t.Fatalf("one halted chain took the whole API out of rotation: %d %+v", code, report)
		}
		detail := checkDetail(report, "money_lanes")
		if !strings.Contains(detail, "halted") ||
			!strings.Contains(detail, "halted-chain-recovery.md") {
			t.Fatalf("money_lanes did not report the halt or its runbook: %q", detail)
		}
		// The lane check only proves the scanner TASK ran. A node serving a
		// stale head shows up here and nowhere else.
		if !strings.Contains(detail, "oldest scanner checkpoint") {
			t.Fatalf("money_lanes did not report scanner freshness: %q", detail)
		}
	})

	t.Run("a process with no scheduler fails closed", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router := mux.NewRouter()
		registerHealthRoutes(router, newReadinessProbe(&app.App{
			Repositories: repositories.NewRepositories(runtimeDB),
		}))

		report, code := getReadiness(t, router)
		if code != http.StatusServiceUnavailable || report.Status != readinessDegraded {
			t.Fatalf("readiness accepted a process with no task scheduler: %d %+v", code, report)
		}
		if detail := checkDetail(report, "tasks"); !strings.Contains(detail, "no task scheduler") {
			t.Fatalf("tasks check detail = %q", detail)
		}
	})

}

// TestReadinessSchemaVersionMustMatchTheShippedHead is the version half of the
// schema check. The four capability probes prove the SHAPE this binary needs
// is present; they say nothing about a database sitting on a version number
// this binary never shipped. A database one migration behind, one ahead, or
// from a different stream entirely passed readiness before this test existed
// -- and would keep passing under an operator's stale FIATLESS_MIGRATIONS_DIR
// bind mount (application/deploy/production/compose.yml), since that mount,
// not the pinned image, is what `migrate` actually applies from.
//
// Each arm only rewrites the recorded version in schema_migrations -- the
// real applied schema underneath is always the one testutil migrates to, so
// what is under test is the comparison itself, not a physically downgraded
// database.
func TestReadinessSchemaVersionMustMatchTheShippedHead(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	t.Run("a database recorded at the shipped head is ready", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		installSchemaMigrationsRow(t, ownerDB, schemahead.Version, false)
		runtimeDB := openRuntimeDatabase(t, ownerDB)
		router, _ := readinessFixture(t, runtimeDB)

		report, code := getReadiness(t, router)
		if code != http.StatusOK || report.Status != readinessReady {
			t.Fatalf("a database at the shipped head %d was not ready: %d %+v", schemahead.Version, code, report)
		}
	})

	t.Run("a database recorded one version behind the shipped head is not ready", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		installSchemaMigrationsRow(t, ownerDB, schemahead.Version-1, false)
		runtimeDB := openRuntimeDatabase(t, ownerDB)
		router, _ := readinessFixture(t, runtimeDB)

		report, code := getReadiness(t, router)
		if code != http.StatusServiceUnavailable || report.Status != readinessDegraded {
			t.Fatalf("a database behind the shipped head still accepted traffic: %d %+v", code, report)
		}
		detail := checkDetail(report, "schema")
		if !strings.Contains(detail, "behind") {
			t.Fatalf("schema check did not name a version mismatch: %q", detail)
		}
		if strings.Contains(detail, "ahead") || strings.Contains(detail, "dirty") {
			t.Fatalf("behind-arm failure is not distinguishable from ahead/dirty: %q", detail)
		}
	})

	t.Run("a database recorded one version ahead of the shipped head is not ready", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		installSchemaMigrationsRow(t, ownerDB, schemahead.Version+1, false)
		runtimeDB := openRuntimeDatabase(t, ownerDB)
		router, _ := readinessFixture(t, runtimeDB)

		report, code := getReadiness(t, router)
		if code != http.StatusServiceUnavailable || report.Status != readinessDegraded {
			t.Fatalf("a database ahead of the shipped head still accepted traffic: %d %+v", code, report)
		}
		detail := checkDetail(report, "schema")
		if !strings.Contains(detail, "ahead") {
			t.Fatalf("schema check did not name a version mismatch: %q", detail)
		}
		if strings.Contains(detail, "behind") || strings.Contains(detail, "dirty") {
			t.Fatalf("ahead-arm failure is not distinguishable from behind/dirty: %q", detail)
		}
	})

	// Not the version half at all -- proves the new comparison did not shadow
	// or blend into the pre-existing dirty check it sits next to.
	t.Run("a dirty migration stream at the shipped head is not ready", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		installSchemaMigrationsRow(t, ownerDB, schemahead.Version, true)
		runtimeDB := openRuntimeDatabase(t, ownerDB)
		router, _ := readinessFixture(t, runtimeDB)

		report, code := getReadiness(t, router)
		if code != http.StatusServiceUnavailable || report.Status != readinessDegraded {
			t.Fatalf("a dirty migration stream still accepted traffic: %d %+v", code, report)
		}
		detail := checkDetail(report, "schema")
		if !strings.Contains(detail, "dirty") {
			t.Fatalf("schema check did not name the dirty stream: %q", detail)
		}
		if strings.Contains(detail, "behind") || strings.Contains(detail, "ahead") {
			t.Fatalf("dirty-arm failure is not distinguishable from a version mismatch: %q", detail)
		}
	})
}

// installSchemaMigrationsRow reproduces what `migrate` leaves behind: a
// schema_migrations table holding exactly the row a binary would see after
// migrating to version (or stopping mid-upgrade at it, if dirty). The test
// harness applies migration files directly rather than through `migrate`
// (see testutil's applyMigrations), so without this the table does not exist
// at all -- exactly the "applied by something other than migrate" case
// checkSchema already tolerates.
//
// The runtime role is granted SELECT explicitly here so this test can
// exercise checkSchema's query at all. Production does NOT have this grant
// today: no migration file names schema_migrations (`migrate` creates it
// outside the tracked schema), and nothing else in this repository's
// provisioning grants it either. Verified on a database provisioned exactly
// as this repo's own scripts provision one -- roles created the way
// bootstrap-db-roles.sh creates them, `migrate up` applied as the schema
// owner: fiatless_runtime gets "ERROR: permission denied for table
// schema_migrations", relacl is NULL, and 83 of the other 90 public tables
// are readable while this one is not. So today readiness fails closed with a
// 503 on every database this repo currently knows how to build --
// checkSchema's own query never returns a row, dirty flag or version alike.
// A PASS in this test file proves the comparison logic is correct; it does
// NOT prove production readiness works, because production is missing this
// grant. Fixing that is a deploy-sequencing decision with its own security
// dimension -- a blanket default-privilege grant would also expose
// admin_users and five evm_sweep_* tables that are deliberately unreadable --
// and is intentionally out of scope for this task.
func installSchemaMigrationsRow(t *testing.T, ownerDB *gorm.DB, version uint64, dirty bool) {
	t.Helper()

	if err := ownerDB.Exec(`CREATE TABLE IF NOT EXISTS public.schema_migrations (
		version BIGINT NOT NULL PRIMARY KEY,
		dirty BOOLEAN NOT NULL
	)`).Error; err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if err := ownerDB.Exec(
		"GRANT SELECT ON public.schema_migrations TO " + testutil.PostgresRuntimeRole,
	).Error; err != nil {
		t.Fatalf("grant schema_migrations to runtime role: %v", err)
	}
	if err := ownerDB.Exec(
		`INSERT INTO public.schema_migrations (version, dirty) VALUES (?, ?)`,
		version, dirty,
	).Error; err != nil {
		t.Fatalf("record schema_migrations row: %v", err)
	}
}

// readinessFixture schedules one recurring task through the real
// tasks.Schedule path, runs it to a first success, and returns a router whose
// /readyz is wired exactly as NewRouter wires it.
func readinessFixture(t *testing.T, runtimeDB *gorm.DB) (*mux.Router, gocron.Scheduler) {
	t.Helper()

	tasks.UseHeartbeats(runtimeDB)
	t.Cleanup(func() { tasks.UseHeartbeats(nil) })

	scheduler, err := gocron.NewScheduler()
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	t.Cleanup(func() { _ = scheduler.Shutdown() })

	// A one-minute cycle runs immediately and then not again for the duration
	// of this test, so the heartbeat the assertions age cannot be refreshed
	// underneath them.
	cycle := time.Minute
	if err := tasks.Schedule(scheduler, tasks.Task{
		Name:       moneyLaneTaskName,
		Timeout:    10 * time.Second,
		CycleDelay: &cycle,
		Do:         func(context.Context) error { return nil },
	}); err != nil {
		t.Fatalf("schedule money lane task: %v", err)
	}
	scheduler.Start()
	waitForTaskState(t, runtimeDB, moneyLaneTaskName, "succeeded")

	a := &app.App{
		Repositories: repositories.NewRepositories(runtimeDB),
		Scheduler:    scheduler,
	}
	router := mux.NewRouter()
	registerHealthRoutes(router, newReadinessProbe(a))
	return router, scheduler
}

func waitForTaskState(t *testing.T, db *gorm.DB, name, want string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var state string
		err := db.Raw(`SELECT state FROM task_health WHERE task_name = ?`, name).Scan(&state).Error
		if err == nil && state == want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("task %s never reached state %q", name, want)
}

func waitForConsecutiveFailures(t *testing.T, db *gorm.DB, name string, want int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var failures int
		err := db.Raw(
			`SELECT consecutive_failures FROM task_health WHERE task_name = ?`, name,
		).Scan(&failures).Error
		if err == nil && failures >= want {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("task %s never reached %d consecutive failures", name, want)
}

func getReadiness(t *testing.T, router *mux.Router) (readinessReport, int) {
	t.Helper()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return decodeReadiness(t, response), response.Code
}

// reportBody is the raw response an unauthenticated caller receives.
func reportBody(t *testing.T, router *mux.Router) string {
	t.Helper()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return response.Body.String()
}

func checkDetail(report readinessReport, name string) string {
	for _, check := range report.Checks {
		if check.Name == name {
			return check.Status + ": " + check.Detail
		}
	}
	return ""
}

func openRuntimeDatabase(t *testing.T, ownerDB *gorm.DB) *gorm.DB {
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
