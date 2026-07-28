package testutil

import (
	"fmt"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// NewEmptyPostgresDB returns a fresh, isolated database with NO migrations
// applied, owned and connected as fiatless_schema_owner.
//
// NewPostgresDB clones the pre-migrated template, which is the right thing for
// every test that wants today's schema. A test that has to build some OTHER
// migration stream — a pinned historical one, for instance — cannot start from
// that clone, because the template already ran today's files. This is that
// starting point. The database is dropped via t.Cleanup.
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
	// Same database-level boundary NewPostgresDB installs: migration 24 owns the
	// in-schema half, but CREATE DATABASE privileges are not schema objects.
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
		&gorm.Config{},
	)
	if err != nil {
		t.Fatalf("connect empty test db %s: %v", name, err)
	}
	// StartSharedPostgres does the same for the template. Without it the public
	// schema stays owned by pg_database_owner and migration 24's REVOKE/GRANT
	// statements do not describe the same object graph a real deployment has.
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
// Tests that read migration files directly (checksum manifests, pinned
// historical replays) need it; applyMigrations already has it internally.
func MigrationsDir(t *testing.T) string {
	t.Helper()

	dir, err := migrationsDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
