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
)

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

// Call once from TestMain before any NewPostgresDB; run the returned cleanup after.
func StartSharedPostgres() (func(), error) {
	ctx := context.Background()

	container, err := tcpostgres.Run(ctx,
		"postgres:18-alpine",
		tcpostgres.WithDatabase(adminDBName),
		tcpostgres.WithUsername(testDBUser),
		tcpostgres.WithPassword(testDBPassword),
		// Nothing a test writes must outlive the container, so it never reaches the disk.
		testcontainers.WithTmpfs(map[string]string{"/var/lib/postgresql": "rw"}),
		testcontainers.WithCmdArgs("-c", "full_page_writes=off", "-c", "max_wal_size=64MB"),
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

	// Build the template, then close the connection: a template database may have no open sessions.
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
		// FILE_COPY: the default WAL_LOG strategy writes the whole template into the WAL for every test.
		"CREATE DATABASE %s TEMPLATE %s OWNER %s STRATEGY FILE_COPY", name, templateDBName, PostgresSchemaOwner,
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
