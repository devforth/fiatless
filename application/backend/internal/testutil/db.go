package testutil

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"fiatless/internal/db"
)

// gormConfig installs the runtime logger at Error: a refused statement is
// logged without its bound parameters, and nothing else prints.
//
// It is also where every refusal in the suite is observed. gorm hands Trace the
// error for every statement it runs, so wrapping the logger sees what the 419
// hand-rolled refusal assertions see without touching one of them -- and sees
// the refusals no assertion looks at, too. Recording inside testutil.Refusal
// would have measured only the sites that had already been migrated to it,
// which is the two that exist.
func gormConfig() *gorm.Config {
	return &gorm.Config{
		Logger: refusalRecordingLogger{Interface: db.Logger().LogMode(gormlogger.Error)},
	}
}

type refusalRecordingLogger struct{ gormlogger.Interface }

// LogMode is overridden rather than inherited: the embedded method returns the
// WRAPPED logger, so a gorm session that adjusts the level would silently
// unwrap the recorder and the log would end mid-suite.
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
	// adminDBName is the maintenance database used to issue CREATE/DROP DATABASE.
	adminDBName = "fiatless"
	// templateDBName holds the migrated schema once; per-test databases are
	// cloned from it via CREATE DATABASE ... TEMPLATE, which is a fast file copy.
	templateDBName = "fiatless_template"
)

// sharedState is the process-wide Postgres container plus the admin connection
// used to clone per-test databases. It is created once by StartSharedPostgres.
type sharedState struct {
	container *tcpostgres.PostgresContainer
	admin     *gorm.DB
	dsnFor    func(dbName, user, password string) string
}

var (
	sharedMu sync.RWMutex
	shared   *sharedState
	dbSeq    atomic.Uint64
)

// StartSharedPostgres boots one Postgres container for the whole test binary
// and prepares a migrated template database; call it once from TestMain before
// any NewPostgresDB, and run the returned cleanup after. Per-test databases
// are cloned from the template, so each test is isolated without paying
// container startup or migration cost.
func StartSharedPostgres() (func(), error) {
	ctx := context.Background()

	container, err := tcpostgres.Run(ctx,
		"postgres:18-alpine",
		tcpostgres.WithDatabase(adminDBName),
		tcpostgres.WithUsername(testDBUser),
		tcpostgres.WithPassword(testDBPassword),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("start postgres test container: %w", err)
	}

	terminate := func() { _ = container.Terminate(context.Background()) }

	host, err := container.Host(ctx)
	if err != nil {
		terminate()
		return nil, fmt.Errorf("get container host: %w", err)
	}
	port, err := container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		terminate()
		return nil, fmt.Errorf("get container port: %w", err)
	}
	dsnFor := func(dbName, user, password string) string {
		return fmt.Sprintf(
			"host=%s port=%s user=%s password=%s dbname=%s sslmode=disable TimeZone=UTC",
			host, port.Port(), user, password, dbName,
		)
	}

	admin, err := gorm.Open(postgres.Open(dsnFor(adminDBName, testDBUser, testDBPassword)), gormConfig())
	if err != nil {
		terminate()
		return nil, fmt.Errorf("connect admin db: %w", err)
	}
	for _, statement := range []string{
		"CREATE ROLE " + PostgresSchemaOwner + " LOGIN PASSWORD '" + testRolePassword + "' NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS",
		"CREATE ROLE " + PostgresRuntimeRole + " LOGIN PASSWORD '" + testRolePassword + "' NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS",
		"CREATE ROLE " + PostgresAdminRole + " LOGIN PASSWORD '" + testRolePassword + "' NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS",
	} {
		if err := admin.Exec(statement).Error; err != nil {
			terminate()
			return nil, fmt.Errorf("create postgres test role: %w", err)
		}
	}

	// Build the template once, then close the connection: a template database
	// may have no open sessions.
	if err := admin.Exec("CREATE DATABASE " + templateDBName + " OWNER " + PostgresSchemaOwner).Error; err != nil {
		terminate()
		return nil, fmt.Errorf("create template db: %w", err)
	}
	templateDB, err := gorm.Open(
		postgres.Open(dsnFor(templateDBName, PostgresSchemaOwner, testRolePassword)),
		gormConfig(),
	)
	if err != nil {
		terminate()
		return nil, fmt.Errorf("connect template db: %w", err)
	}
	if err := templateDB.Exec("ALTER SCHEMA public OWNER TO " + PostgresSchemaOwner).Error; err != nil {
		closeGorm(templateDB)
		terminate()
		return nil, fmt.Errorf("assign template public schema owner: %w", err)
	}
	if err := applyMigrations(templateDB); err != nil {
		closeGorm(templateDB)
		terminate()
		return nil, fmt.Errorf("migrate template db: %w", err)
	}
	closeGorm(templateDB)

	sharedMu.Lock()
	shared = &sharedState{container: container, admin: admin, dsnFor: dsnFor}
	sharedMu.Unlock()

	cleanup := func() {
		sharedMu.Lock()
		defer sharedMu.Unlock()
		if shared != nil {
			closeGorm(shared.admin)
			shared = nil
		}
		terminate()
	}
	return cleanup, nil
}

// NewPostgresDB returns a fresh database cloned from the migrated template (a
// millisecond-scale file copy), dropped via t.Cleanup.
func NewPostgresDB(t *testing.T) *gorm.DB {
	t.Helper()

	sharedMu.RLock()
	s := shared
	sharedMu.RUnlock()
	if s == nil {
		t.Fatal("shared postgres not started; call testutil.StartSharedPostgres() in TestMain")
	}

	name := fmt.Sprintf("test_%d", dbSeq.Add(1))
	if err := s.admin.Exec(fmt.Sprintf(
		"CREATE DATABASE %s TEMPLATE %s OWNER %s", name, templateDBName, PostgresSchemaOwner,
	)).Error; err != nil {
		t.Fatalf("create test db %s: %v", name, err)
	}
	// CREATE DATABASE does not copy the template's catalog ACL, so the
	// database-level boundary is mirrored before opening the clone.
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
		// Close our pool first, then force-drop (terminates any lingering
		// backends) so a leaked connection can't keep the DB around.
		closeGorm(db)
		if err := s.admin.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name)).Error; err != nil {
			t.Logf("drop test db %s: %v", name, err)
		}
	})
	return db
}

// PostgresRoleDSN returns a connection string for a fixed application role in
// db's isolated test database, for real-login tests.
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

// WithPostgresRole pins one physical test-superuser connection to db's cloned
// database, assumes a restricted application role for run, and resets it
// after.
//
// SET ROLE, not a fresh login: PostgreSQL resolves privilege checks against
// current_user, which SET ROLE changes, so the grants under test are enforced
// exactly as they are in production. What it does not change is session_user --
// and no object in this schema reads it, which
// TestNoSchemaObjectBranchesOnSessionUser holds true. Should that test ever go
// red, this helper has gone blind and the affected tests need PostgresRoleDSN.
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
		postgres.Open(s.dsnFor(databaseName, testDBUser, testDBPassword)),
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
		// The callback gets its own statement chain: permission-denial errors
		// must not poison the pinned handle the deferred RESET ROLE needs.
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
