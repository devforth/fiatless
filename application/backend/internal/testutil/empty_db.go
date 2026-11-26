package testutil

import (
	"fmt"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func MigrationsDir(t *testing.T) string {
	t.Helper()

	dir, err := migrationsDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// A database with no schema, as bootstrap-db-roles.sh leaves one for the first migration: the schema owner owns it and
// its public schema. Returns the schema owner's connection string; dropped at the test's end.
func NewEmptyPostgresDatabase(t *testing.T) string {
	t.Helper()
	NeedsPostgres(t)

	sharedMu.RLock()
	s := shared
	sharedMu.RUnlock()
	if s == nil {
		t.Fatal("shared postgres not started; call testutil.StartSharedPostgres() in TestMain")
	}
	name := fmt.Sprintf("%s%d", s.dbPrefix, dbSeq.Add(1))
	if err := s.admin.Exec("CREATE DATABASE " + name + " OWNER " + PostgresSchemaOwner).Error; err != nil {
		t.Fatalf("create empty db %s: %v", name, err)
	}
	t.Cleanup(func() {
		if err := s.admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error; err != nil {
			t.Logf("drop empty db %s: %v", name, err)
		}
	})
	dsn := s.dsnFor(name, PostgresSchemaOwner, testRolePassword)
	owner, err := gorm.Open(postgres.Open(dsn), gormConfig())
	if err != nil {
		t.Fatalf("connect empty db %s: %v", name, err)
	}
	defer closeGorm(owner)
	if err := owner.Exec("ALTER SCHEMA public OWNER TO " + PostgresSchemaOwner).Error; err != nil {
		t.Fatalf("assign empty db %s public schema owner: %v", name, err)
	}
	return dsn
}
