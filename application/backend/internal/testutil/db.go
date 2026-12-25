package testutil

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/devforth/fiatless/application/backend/internal/db"
)

// Error-level runtime logger, wrapped so every refused statement in the suite is recorded.
func gormConfig() *gorm.Config {
	return &gorm.Config{
		Logger: refusalRecordingLogger{Interface: db.Logger().LogMode(gormlogger.Error)},
	}
}

type refusalRecordingLogger struct{ gormlogger.Interface }

// Overridden: the embedded LogMode returns the wrapped logger and would drop the recorder.
func (l refusalRecordingLogger) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	return refusalRecordingLogger{Interface: l.Interface.LogMode(level)}
}

func (l refusalRecordingLogger) Trace(
	ctx context.Context, begin time.Time, fc func() (string, int64), err error,
) {
	if err != nil {
		recordRefusalError(err)
	}
	l.Interface.Trace(ctx, begin, fc, err)
}

const (
	testDBUser          = "fiatless"
	testDBPassword      = "fiatless"
	testRolePassword    = "fiatless-test-role"
	PostgresSchemaOwner = "fiatless_schema_owner"
	PostgresRuntimeRole = "fiatless_runtime"
	PostgresAdminRole   = "fiatless_admin"
	adminDBName         = "fiatless"
	templateDBName      = "fiatless_template"
	// A running server's superuser DSN (scripts/test-postgres.sh env): StartSharedPostgres then starts no container.
	postgresDSNEnv = "FIATLESS_TEST_POSTGRES_DSN"
	// What every test server, script and CI job starts (TestEveryPostgresPinIsTheTestServers).
	PostgresImage = "postgres:19.0-alpine3.25@sha256:ccbaa9d38cdd48ded82d58c008539b7548dc854a5691aa1807f07f64d4104f54"
)

type sharedState struct {
	admin                    *gorm.DB
	dsnFor                   func(dbName, user, password string) string
	superuser, superPassword string
	template, dbPrefix       string
}

var (
	sharedMu sync.RWMutex
	shared   *sharedState
	dbSeq    atomic.Uint64
	startSeq atomic.Uint64
)

// Call once from TestMain before any NewPostgresDB; run the returned cleanup after. Under -short it starts nothing.
func StartSharedPostgres() (func(), error) {
	// TestMain runs before go test parses its flags.
	if !flag.Parsed() {
		flag.Parse()
	}
	if testing.Short() {
		return func() {}, nil
	}
	start := func() (*sharedState, func(), error) { return startPostgresContainer(true) }
	if dsn := strings.TrimSpace(os.Getenv(postgresDSNEnv)); dsn != "" {
		start = func() (*sharedState, func(), error) { return useRunningPostgres(dsn) }
	}
	s, stop, err := start()
	if err != nil {
		return nil, err
	}
	sharedMu.Lock()
	shared = s
	sharedMu.Unlock()
	return func() {
		sharedMu.Lock()
		if shared == s {
			shared = nil
		}
		sharedMu.Unlock()
		stop()
	}, nil
}

// NeedsPostgres skips the test under go test -short, which runs every test that needs neither PostgreSQL nor Docker.
func NeedsPostgres(t testing.TB) {
	t.Helper()
	if testing.Short() {
		t.Skip("needs PostgreSQL; go test -short skips it")
	}
}

// For a test that needs a server to itself: on a shared server it gets a container for its duration; otherwise
// its package's own container serves it. Not from a parallel test: the switch is package-wide.
func StartOwnPostgres(t *testing.T) {
	t.Helper()
	NeedsPostgres(t)
	if strings.TrimSpace(os.Getenv(postgresDSNEnv)) == "" {
		return
	}
	useOwnPostgres(t, true)
}

// For a test whose data is too big for a server in memory, above about 4 GB: a server of its own whose data sits on the
// container's volume; Terminate removes both. Not from a parallel test.
func StartOwnDiskPostgres(t *testing.T) {
	t.Helper()
	NeedsPostgres(t)
	useOwnPostgres(t, false)
}

// A server of another release, image pinned by digest, for a test of its refusal: in memory, empty, and its
// superuser's plaintext connection string returned. Terminate removes it.
func StartPostgresRelease(t *testing.T, image string) string {
	t.Helper()
	NeedsPostgres(t)
	ctx := context.Background()
	container, err := tcpostgres.Run(ctx, image, tcpostgres.WithDatabase("fiatless"),
		tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("release-check"),
		// From 18 the data lives under /var/lib/postgresql, and a mount at its data/ is refused.
		testcontainers.WithTmpfs(map[string]string{"/var/lib/postgresql": "rw"}),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	if err != nil {
		t.Fatalf("start %s: %v", image, err)
	}
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	return dsn
}

func useOwnPostgres(t *testing.T, inMemory bool) {
	t.Helper()
	s, stop, err := startPostgresContainer(inMemory)
	if err != nil {
		t.Fatal(err)
	}
	sharedMu.Lock()
	previous := shared
	shared = s
	sharedMu.Unlock()
	t.Cleanup(func() {
		sharedMu.Lock()
		shared = previous
		sharedMu.Unlock()
		stop()
	})
}

func startPostgresContainer(inMemory bool) (*sharedState, func(), error) {
	ctx := context.Background()

	options := []testcontainers.ContainerCustomizer{
		tcpostgres.WithDatabase(adminDBName),
		tcpostgres.WithUsername(testDBUser),
		tcpostgres.WithPassword(testDBPassword),
		testcontainers.WithCmdArgs("-c", "full_page_writes=off", "-c", "max_wal_size=64MB"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60 * time.Second),
		),
	}
	if inMemory {
		// Nothing a test writes must outlive the container, so it never reaches the disk.
		options = append(options, testcontainers.WithTmpfs(map[string]string{"/var/lib/postgresql": "rw"}))
	}
	container, err := tcpostgres.Run(ctx, PostgresImage, options...)
	if err != nil {
		return nil, nil, fmt.Errorf("start postgres test container: %w", err)
	}

	terminate := func() { _ = container.Terminate(context.Background()) }

	host, err := container.Host(ctx)
	if err != nil {
		terminate()
		return nil, nil, fmt.Errorf("get container host: %w", err)
	}
	port, err := container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		terminate()
		return nil, nil, fmt.Errorf("get container port: %w", err)
	}
	s := newSharedState(host, port.Port(), testDBUser, testDBPassword, templateDBName, "test_")
	if err := s.prepare(adminDBName); err != nil {
		terminate()
		return nil, nil, err
	}
	return s, func() { closeGorm(s.admin); terminate() }, nil
}

// Suites from several worktrees share the server, so every name carries this binary's package and pid.
func useRunningPostgres(dsn string) (*sharedState, func(), error) {
	config, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", postgresDSNEnv, err)
	}
	prefix := fmt.Sprintf("t_%s_%d_%d_",
		identifier(strings.TrimSuffix(filepath.Base(os.Args[0]), ".test")), os.Getpid(), startSeq.Add(1))
	s := newSharedState(config.Host, fmt.Sprint(config.Port), config.User, config.Password, prefix+"template", prefix)
	stop := func() {
		if s.admin != nil {
			s.dropDatabases()
			closeGorm(s.admin)
		}
	}
	if err := s.prepare(config.Database); err != nil {
		stop()
		return nil, nil, err
	}
	return s, stop, nil
}

func newSharedState(host, port, superuser, superPassword, template, dbPrefix string) *sharedState {
	return &sharedState{
		dsnFor: func(dbName, user, password string) string {
			return fmt.Sprintf(
				"host=%s port=%s user=%s password=%s dbname=%s sslmode=disable TimeZone=UTC",
				host, port, dsnValue(user), dsnValue(password), dsnValue(dbName),
			)
		},
		superuser: superuser, superPassword: superPassword, template: template, dbPrefix: dbPrefix,
	}
}

// Opens the admin connection, makes the roles and builds the migrated template.
func (s *sharedState) prepare(adminDB string) error {
	admin, err := gorm.Open(postgres.Open(s.dsnFor(adminDB, s.superuser, s.superPassword)), gormConfig())
	if err != nil {
		return fmt.Errorf("connect admin db: %w", err)
	}
	s.admin = admin
	var version int
	if err := admin.Raw("SELECT current_setting('server_version_num')::integer").Scan(&version).Error; err != nil {
		return fmt.Errorf("read the server's version: %w", err)
	}
	if err := sameRelease(version); err != nil {
		return err
	}
	for _, role := range []string{PostgresSchemaOwner, PostgresRuntimeRole, PostgresAdminRole} {
		// Roles are cluster-wide: a suite sharing the server may have made them already, or be making them now.
		if err := admin.Exec("DO $$ BEGIN CREATE ROLE " + role + " LOGIN PASSWORD '" + testRolePassword +
			"' NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS;" +
			" EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $$").Error; err != nil {
			return fmt.Errorf("create postgres test role: %w", err)
		}
	}

	// Build the template, then close the connection: a template database may have no open sessions.
	if err := admin.Exec("CREATE DATABASE " + s.template + " OWNER " + PostgresSchemaOwner).Error; err != nil {
		return fmt.Errorf("create template db: %w", err)
	}
	templateDB, err := gorm.Open(
		postgres.Open(s.dsnFor(s.template, PostgresSchemaOwner, testRolePassword)),
		gormConfig(),
	)
	if err != nil {
		return fmt.Errorf("connect template db: %w", err)
	}
	defer closeGorm(templateDB)
	if err := templateDB.Exec("ALTER SCHEMA public OWNER TO " + PostgresSchemaOwner).Error; err != nil {
		return fmt.Errorf("assign template public schema owner: %w", err)
	}
	if err := applyMigrations(templateDB, s.dsnFor(s.template, PostgresSchemaOwner, testRolePassword)); err != nil {
		return fmt.Errorf("migrate template db: %w", err)
	}
	// Only a test analyzes its database: autovacuum comes by within a minute, so on a slow host "statistics from before
	// the rows" would be fresh ones.
	if err := templateDB.Exec(`
		DO $$ DECLARE owned regclass; BEGIN
			FOR owned IN SELECT oid FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r' LOOP
				EXECUTE format('ALTER TABLE %s SET (autovacuum_enabled = false)', owned);
			END LOOP;
		END $$`).Error; err != nil {
		return fmt.Errorf("turn autovacuum off in the template: %w", err)
	}
	// The shipped Auto holds every payout of a database with no USD rates: a test of the approval sets its own mode.
	if err := templateDB.Exec(`UPDATE payout_approval_settings SET mode = 'off'`).Error; err != nil {
		return fmt.Errorf("turn payout approval off in the template: %w", err)
	}
	return nil
}

// The release PostgresImage's tag names: 19.0-alpine3.25 is 19 and 0.
func postgresImageRelease() (major, minor int, err error) {
	_, err = fmt.Sscanf(strings.TrimPrefix(PostgresImage, "postgres:"), "%d.%d-", &major, &minor)
	return major, minor, err
}

// A server's server_version_num must be PostgresImage's release: a shared server keeps the one it started with.
func sameRelease(version int) error {
	major, minor, err := postgresImageRelease()
	if err != nil {
		return fmt.Errorf("read the release of %s: %w", PostgresImage, err)
	}
	if version != major*10000+minor {
		return fmt.Errorf("the test server runs PostgreSQL %d.%d, not %s: once no suite uses it, run "+
			"scripts/test-postgres.sh stop, then start", version/10000, version%10000, PostgresImage)
	}
	return nil
}

// The template and every test database this state made, by their shared prefix.
func (s *sharedState) dropDatabases() {
	var names []string
	if err := s.admin.Raw("SELECT datname FROM pg_database WHERE starts_with(datname, ?)", s.dbPrefix).
		Scan(&names).Error; err != nil {
		fmt.Fprintf(os.Stderr, "list test databases %s*: %v\n", s.dbPrefix, err)
	}
	for _, name := range names {
		if err := s.admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error; err != nil {
			fmt.Fprintf(os.Stderr, "drop test database %s: %v\n", name, err)
		}
	}
}

// Quoted only where a keyword/value DSN needs it: an empty value (a DSN without a password or dbname), a space, a quote.
func dsnValue(value string) string {
	if value != "" && !strings.ContainsAny(value, " \t\n\r\v\f'\\") {
		return value
	}
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(value) + "'"
}

// Lower-case letters, digits and underscores, and short: a database name needs no quoting and fits 63 bytes.
func identifier(name string) string {
	name = strings.Map(func(r rune) rune {
		if 'a' <= r && r <= 'z' || '0' <= r && r <= '9' {
			return r
		}
		return '_'
	}, strings.ToLower(name))
	return name[:min(len(name), 20)]
}

func NewPostgresDB(t *testing.T) *gorm.DB {
	t.Helper()
	NeedsPostgres(t)

	sharedMu.RLock()
	s := shared
	sharedMu.RUnlock()
	if s == nil {
		t.Fatal("shared postgres not started; call testutil.StartSharedPostgres() in TestMain")
	}
	return newDatabaseFrom(t, s, s.template)
}

// A test database built from template, dropped at the test's end.
func newDatabaseFrom(t *testing.T, s *sharedState, template string) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("%s%d", s.dbPrefix, dbSeq.Add(1))
	if err := s.admin.Exec(fmt.Sprintf(
		// FILE_COPY: the default WAL_LOG strategy writes the whole template into the WAL for every test.
		"CREATE DATABASE %s TEMPLATE %s OWNER %s STRATEGY FILE_COPY", name, template, PostgresSchemaOwner,
	)).Error; err != nil {
		t.Fatalf("create test db %s: %v", name, err)
	}
	// CREATE DATABASE does not copy the template's database ACL; mirror it.
	if err := s.admin.Exec(fmt.Sprintf(
		"REVOKE ALL PRIVILEGES ON DATABASE %s FROM PUBLIC, %s, %s",
		name, PostgresRuntimeRole, PostgresAdminRole,
	)).Error; err != nil {
		t.Fatalf("revoke test db %s public/application privileges: %v", name, err)
	}
	if err := s.admin.Exec(fmt.Sprintf(
		"GRANT CONNECT ON DATABASE %s TO %s, %s",
		name, PostgresRuntimeRole, PostgresAdminRole,
	)).Error; err != nil {
		t.Fatalf("grant test db %s application connect: %v", name, err)
	}

	db, err := gorm.Open(
		postgres.Open(s.dsnFor(name, PostgresSchemaOwner, testRolePassword)),
		gormConfig(),
	)
	if err != nil {
		t.Fatalf("connect test db %s: %v", name, err)
	}

	t.Cleanup(func() {
		sharedMu.RLock()
		live := shared == s
		sharedMu.RUnlock()
		// A test that stopped its own container left nothing to check.
		if live {
			CheckWebhookEvents(t, db)
			CheckPayoutEvents(t, db)
			CheckOwnSpendVerdicts(t, db)
			CheckCustodyTotals(t, db)
		}
		closeGorm(db)
		if err := s.admin.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name)).Error; err != nil {
			t.Logf("drop test db %s: %v", name, err)
		}
	})
	return db
}

func PostgresRoleDSN(t *testing.T, db *gorm.DB, role string) string {
	t.Helper()

	switch role {
	case PostgresRuntimeRole, PostgresAdminRole:
	default:
		t.Fatalf("unsupported postgres test role %q", role)
	}

	var databaseName string
	if err := db.Raw("SELECT current_database()").Scan(&databaseName).Error; err != nil {
		t.Fatalf("read postgres test database name: %v", err)
	}
	sharedMu.RLock()
	s := shared
	sharedMu.RUnlock()
	if s == nil {
		t.Fatal("shared postgres not started; call testutil.StartSharedPostgres() in TestMain")
	}
	return s.dsnFor(databaseName, role, testRolePassword)
}

// SET ROLE enforces grants as production does (checks use current_user); session_user is unchanged,
// which is safe while TestNoSchemaObjectBranchesOnSessionUser passes.
func WithPostgresRole(t *testing.T, db *gorm.DB, role string, run func(*gorm.DB)) {
	t.Helper()

	quotedRole := ""
	switch role {
	case PostgresRuntimeRole:
		quotedRole = `"` + PostgresRuntimeRole + `"`
	case PostgresAdminRole:
		quotedRole = `"` + PostgresAdminRole + `"`
	default:
		t.Fatalf("unsupported postgres test role %q", role)
	}

	var databaseName string
	if err := db.Raw("SELECT current_database()").Scan(&databaseName).Error; err != nil {
		t.Fatalf("read postgres test database name: %v", err)
	}
	sharedMu.RLock()
	s := shared
	sharedMu.RUnlock()
	if s == nil {
		t.Fatal("shared postgres not started; call testutil.StartSharedPostgres() in TestMain")
	}
	adminDB, err := gorm.Open(
		postgres.Open(s.dsnFor(databaseName, s.superuser, s.superPassword)),
		gormConfig(),
	)
	if err != nil {
		t.Fatalf("connect postgres role test database: %v", err)
	}
	defer closeGorm(adminDB)

	err = adminDB.Connection(func(roleDB *gorm.DB) (callbackErr error) {
		if err := roleDB.Exec("SET ROLE " + quotedRole).Error; err != nil {
			return fmt.Errorf("set postgres role %s: %w", role, err)
		}
		defer func() {
			if err := roleDB.Exec("RESET ROLE").Error; err != nil && callbackErr == nil {
				callbackErr = fmt.Errorf("reset postgres role %s: %w", role, err)
			}
		}()

		var currentUser string
		if err := roleDB.Raw("SELECT current_user").Scan(&currentUser).Error; err != nil {
			return fmt.Errorf("read current postgres role: %w", err)
		}
		if currentUser != role {
			return fmt.Errorf("current postgres role is %q, want %q", currentUser, role)
		}
		// A fresh statement chain, so a permission error cannot poison the handle RESET ROLE needs.
		run(roleDB.Session(&gorm.Session{NewDB: true}))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func closeGorm(db *gorm.DB) {
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
}

func WaitForLockWait(t *testing.T, db *gorm.DB, queryFragment string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := db.Raw(`
			SELECT EXISTS (
				SELECT 1
				  FROM pg_stat_activity
				 WHERE datname = current_database()
				   AND pid <> pg_backend_pid()
				   AND state = 'active'
				   AND wait_event_type = 'Lock'
				   AND query LIKE ?
			)
		`, "%"+queryFragment+"%").Scan(&waiting).Error; err != nil {
			t.Fatalf("inspect sweep reservation lock waiter: %v", err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("sweep reservation query containing %q did not wait on a lock", queryFragment)
}

// Runs the door while a lane holds the payout's case: it must wait there with the payout still free, or it and a lane
// that goes from the case to the payout deadlock. Answers the door's own result once the lane lets go.
func DoorBehindALockedPayoutCase(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, door func() error) error {
	t.Helper()
	lane := db.Begin()
	defer lane.Rollback()
	var held []uuid.UUID
	if err := lane.Raw(`SELECT id FROM outbound_reconciliation_cases WHERE withdrawal_id = ? FOR UPDATE`,
		withdrawalID).Scan(&held).Error; err != nil || len(held) == 0 {
		t.Fatalf("lock the payout's cases: %d held, %v", len(held), err)
	}
	answer := make(chan error, 1)
	go func() { answer <- door() }()
	// pg_locks: the runtime role's queries are hidden from this session, its waits are not.
	for deadline, waiting := time.Now().Add(5*time.Second), int64(0); waiting == 0; time.Sleep(10 * time.Millisecond) {
		if err := db.Raw(`SELECT count(*) FROM pg_locks WHERE NOT granted AND pid IN (
			SELECT pid FROM pg_stat_activity WHERE datname = current_database())`).Scan(&waiting).Error; err != nil ||
			waiting == 0 && time.Now().After(deadline) {
			t.Fatalf("the door did not wait for the payout's case: %v", err)
		}
	}
	if err := lane.Exec(`SELECT 1 FROM withdrawals WHERE id = ? FOR UPDATE NOWAIT`, withdrawalID).Error; err != nil {
		t.Fatalf("the door locked the payout before its cases: %v", err)
	}
	if err := lane.Commit().Error; err != nil {
		t.Fatal(err)
	}
	return <-answer
}

// A pool logged in as the runtime role, the only role the binary connects as.
func RuntimeRoleDB(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	runtime, err := gorm.Open(postgres.Open(
		PostgresRoleDSN(t, db, PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := runtime.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return runtime
}
