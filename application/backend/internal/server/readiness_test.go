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
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	schemahead "github.com/devforth/fiatless/application/backend"
	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const (
	moneyLaneTaskName   = "ReadinessMoneyLane"
	failingLaneTaskName = "ReadinessFailingLane"
	wedgedLaneTaskName  = "ReadinessWedgedLane"
	// Named like CreateWalletBackfillTask's one-shot per-wallet jobs.
	backfillTaskName = "WalletBackfill-readiness-fixture"
)

func TestReadinessAnswersFromRealState(t *testing.T) {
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
		if detail := checkDetail(report, "money_lanes"); !strings.Contains(detail, "no chain is enabled") {
			t.Fatalf("money_lanes check did not report the lane inventory: %q", detail)
		}
	})

	t.Run("a money lane that stops heart-beating goes un-ready", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router, _ := readinessFixture(t, runtimeDB)

		if report, code := getReadiness(t, router); report.Status != readinessReady {
			t.Fatalf("fixture was not ready before the lane stopped: %d %+v", code, report)
		}
		// Shift every column together: a partial shift violates the clock CHECKs and passes for the wrong reason.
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

		// As the schema owner: the runtime role has no DELETE here, so a lane cannot erase its own health.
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

	t.Run("a lane that fails every cycle goes un-ready", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router, scheduler := readinessFixture(t, runtimeDB)

		cycle := time.Second
		if err := tasks.Schedule(scheduler, runtimeDB, tasks.Task{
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
		if body := reportBody(t, router); strings.Contains(body, "node refused the request") {
			t.Fatalf("the unauthenticated readiness body echoed provider error text: %s", body)
		}
	})

	t.Run("a lane wedged past its own timeout is un-ready", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router, scheduler := readinessFixture(t, runtimeDB)

		release := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

		cycle := time.Minute
		if err := tasks.Schedule(scheduler, runtimeDB, tasks.Task{
			Name:       wedgedLaneTaskName,
			Timeout:    10 * time.Second,
			CycleDelay: &cycle,
			Do:         func(context.Context) error { <-release; return nil },
		}); err != nil {
			t.Fatalf("schedule wedged lane: %v", err)
		}
		waitForTaskState(t, runtimeDB, wedgedLaneTaskName, "running")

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

	t.Run("an in-flight wallet backfill neither un-readies nor is recorded", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router, scheduler := readinessFixture(t, runtimeDB)

		started, release := make(chan struct{}), make(chan struct{})
		var startOnce, releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

		if err := tasks.Schedule(scheduler, runtimeDB, tasks.Task{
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

	t.Run("a halted scanner is reported without withholding traffic", func(t *testing.T) {
		ownerDB := testutil.NewPostgresDB(t)
		halted := seedHaltedCheckpoint(t, ownerDB)
		runtimeDB := openRuntimeDatabase(t, ownerDB)
		router, _ := readinessFixture(t, runtimeDB, halted)

		report, code := getReadiness(t, router)
		if code != http.StatusOK || report.Status != readinessReady {
			t.Fatalf("one halted chain took the whole API out of rotation: %d %+v", code, report)
		}
		detail := checkDetail(report, "money_lanes")
		if !strings.Contains(detail, "1 checkpoint(s) halted: metrics scrape test (reorg deeper than policy)") ||
			!strings.Contains(detail, "— see https://fiatless.devforth.io/operate/incidents/halted-scanner") {
			t.Fatalf("money_lanes did not name the halted network, its reason and the runbook: %q", detail)
		}
		if !strings.Contains(detail, "oldest scanner checkpoint") {
			t.Fatalf("money_lanes did not report scanner freshness: %q", detail)
		}
	})

	t.Run("a process with no scheduler fails closed", func(t *testing.T) {
		runtimeDB := openRuntimeDatabase(t, testutil.NewPostgresDB(t))
		router := routes.NewRouter()
		registerHealthRoutes(router, newReadinessProbe(&app.App{
			Repositories: repositories.NewRepositories(runtimeDB),
		}), readsDetails)

		report, code := getReadiness(t, router)
		if code != http.StatusServiceUnavailable || report.Status != readinessDegraded {
			t.Fatalf("readiness accepted a process with no task scheduler: %d %+v", code, report)
		}
		if detail := checkDetail(report, "tasks"); !strings.Contains(detail, "no task scheduler") {
			t.Fatalf("tasks check detail = %q", detail)
		}
	})

}

// Each arm rewrites only the recorded version: the comparison is under test, not a downgraded schema.
func TestReadinessSchemaVersionMustMatchTheShippedHead(t *testing.T) {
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

// The definitions fiatless migrate recorded against those this binary ships: one missing or of another text is not
// ready and named; one this binary does not ship is named and ready.
func TestReadinessComparesTheAppliedDefinitionsWithThisBinarys(t *testing.T) {
	const function, view = "functions/validate_new_history_backfill_job_asset.sql",
		"views/deposit_wallet_accepted_assets.sql"
	for _, testCase := range []struct {
		name   string
		edit   func(map[string]string)
		status string
		names  string
	}{
		{name: "the shipped definitions", edit: func(map[string]string) {}, status: readinessReady},
		{name: "one of another text", edit: func(recorded map[string]string) { recorded[function] = "edited" },
			status: readinessDegraded, names: "another text: " + function},
		{name: "one missing", edit: func(recorded map[string]string) { delete(recorded, view) },
			status: readinessDegraded, names: "missing: " + view},
		{name: "one not shipped", edit: func(recorded map[string]string) { recorded["functions/retired.sql"] = "x" },
			status: readinessReady, names: "definitions this binary does not ship: functions/retired.sql"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			ownerDB := testutil.NewPostgresDB(t)
			installSchemaMigrationsRow(t, ownerDB, schemahead.Version, false)
			testutil.InstallSchemaDefinitions(t, ownerDB, testCase.edit)
			router, _ := readinessFixture(t, openRuntimeDatabase(t, ownerDB))

			report, _ := getReadiness(t, router)
			detail := checkDetail(report, "schema")
			if report.Status != testCase.status || !strings.Contains(detail, testCase.names) {
				t.Fatalf("readiness = %s, schema check %q; want %s naming %q", report.Status, detail, testCase.status,
					testCase.names)
			}
		})
	}
}

// The CREATE and GRANT restate what migrations already do, for databases built some other way.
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

// composed are the networks the process runs.
func readinessFixture(t *testing.T, runtimeDB *gorm.DB, composed ...uuid.UUID) (*routes.Router, gocron.Scheduler) {
	t.Helper()

	scheduler, err := gocron.NewScheduler()
	if err != nil {
		t.Fatalf("create scheduler: %v", err)
	}
	t.Cleanup(func() { _ = scheduler.Shutdown() })

	// A one-minute cycle runs once during the test, so the aged heartbeat cannot be refreshed underneath.
	cycle := time.Minute
	if err := tasks.Schedule(scheduler, runtimeDB, tasks.Task{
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
	if len(composed) > 0 {
		a.Chains = []chains.Chain{stubChain{networks: composed}}
	}
	router := routes.NewRouter()
	registerHealthRoutes(router, newReadinessProbe(a), readsDetails)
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

func getReadiness(t *testing.T, router *routes.Router) (readinessReport, int) {
	t.Helper()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return decodeReadiness(t, response), response.Code
}

func reportBody(t *testing.T, router *routes.Router) string {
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
