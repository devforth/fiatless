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
)

const (
	testDBUser     = "fiatless"
	testDBPassword = "fiatless"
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
	dsnFor    func(dbName string) string
}

var (
	sharedMu sync.RWMutex
	shared   *sharedState
	dbSeq    atomic.Uint64
)

// StartSharedPostgres boots a single Postgres container for the whole test
// binary and prepares a migrated template database. Call it once from a
// package's TestMain, before any NewPostgresDB call, and run the returned
// cleanup when the tests finish.
//
// Sharing one container (the expensive part, ~seconds) and cloning cheap
// per-test databases from a pre-migrated template keeps each test fully
// isolated without paying container startup or migration cost per test.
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
	dsnFor := func(dbName string) string {
		return fmt.Sprintf(
			"host=%s port=%s user=%s password=%s dbname=%s sslmode=disable TimeZone=UTC",
			host, port.Port(), testDBUser, testDBPassword, dbName,
		)
	}

	admin, err := gorm.Open(postgres.Open(dsnFor(adminDBName)), &gorm.Config{})
	if err != nil {
		terminate()
		return nil, fmt.Errorf("connect admin db: %w", err)
	}

	// Build the template once: create it, apply migrations, then close the
	// connection so it has no open sessions (a prerequisite for being used as a
	// CREATE DATABASE template).
	if err := admin.Exec("CREATE DATABASE " + templateDBName).Error; err != nil {
		terminate()
		return nil, fmt.Errorf("create template db: %w", err)
	}
	templateDB, err := gorm.Open(postgres.Open(dsnFor(templateDBName)), &gorm.Config{})
	if err != nil {
		terminate()
		return nil, fmt.Errorf("connect template db: %w", err)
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

// NewPostgresDB returns a fresh, isolated database cloned from the migrated
// template prepared by StartSharedPostgres. Cloning is a millisecond-scale file
// copy, so each test gets its own empty schema cheaply. The database is dropped
// via t.Cleanup.
func NewPostgresDB(t *testing.T) *gorm.DB {
	t.Helper()

	sharedMu.RLock()
	s := shared
	sharedMu.RUnlock()
	if s == nil {
		t.Fatal("shared postgres not started; call testutil.StartSharedPostgres() in TestMain")
	}

	name := fmt.Sprintf("test_%d", dbSeq.Add(1))
	if err := s.admin.Exec(fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", name, templateDBName)).Error; err != nil {
		t.Fatalf("create test db %s: %v", name, err)
	}

	db, err := gorm.Open(postgres.Open(s.dsnFor(name)), &gorm.Config{})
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

func closeGorm(db *gorm.DB) {
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
}
