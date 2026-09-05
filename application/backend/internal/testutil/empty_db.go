package testutil

import (
	"fmt"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// NewEmptyPostgresDB returns a fresh database with no migrations applied,
// connected as fiatless_schema_owner, for tests that build another migration
// stream. Dropped via t.Cleanup.
func NewEmptyPostgresDB(t *testing.T) *gorm.DB {
	t.Helper()

	sharedMu.RLock()
	s := shared
	sharedMu.RUnlock()
	if s == nil {
		t.Fatal("shared postgres not started; call testutil.StartSharedPostgres() in TestMain")
	}

	name := fmt.Sprintf("empty_%d", dbSeq.Add(1))
	if err := s.admin.Exec(fmt.Sprintf(
		"CREATE DATABASE %s OWNER %s", name, PostgresSchemaOwner,
	)).Error; err != nil {
		t.Fatalf("create empty test db %s: %v", name, err)
	}
	// Same database-level boundary NewPostgresDB installs; CREATE DATABASE
	// privileges are not schema objects.
	if err := s.admin.Exec(fmt.Sprintf(
		"REVOKE ALL PRIVILEGES ON DATABASE %s FROM PUBLIC, %s, %s, %s",
		name, PostgresRuntimeRole, PostgresAdminRole, PostgresSweepWriter,
	)).Error; err != nil {
		t.Fatalf("revoke empty test db %s public/application privileges: %v", name, err)
	}
	if err := s.admin.Exec(fmt.Sprintf(
		"GRANT CONNECT ON DATABASE %s TO %s, %s, %s",
		name, PostgresRuntimeRole, PostgresAdminRole, PostgresSweepWriter,
	)).Error; err != nil {
		t.Fatalf("grant empty test db %s application connect: %v", name, err)
	}

	db, err := gorm.Open(
		postgres.Open(s.dsnFor(name, PostgresSchemaOwner, testRolePassword)),
		gormConfig(),
	)
	if err != nil {
		t.Fatalf("connect empty test db %s: %v", name, err)
	}
	// As for the template: otherwise public stays owned by pg_database_owner and
	// the REVOKE/GRANT statements describe a different object graph.
	if err := db.Exec("ALTER SCHEMA public OWNER TO " + PostgresSchemaOwner).Error; err != nil {
		t.Fatalf("assign empty test db %s public schema owner: %v", name, err)
	}

	t.Cleanup(func() {
		closeGorm(db)
		if err := s.admin.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name)).Error; err != nil {
			t.Logf("drop empty test db %s: %v", name, err)
		}
	})
	return db
}

// MigrationsDir returns the absolute path of the backend migrations directory.
func MigrationsDir(t *testing.T) string {
	t.Helper()

	dir, err := migrationsDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
