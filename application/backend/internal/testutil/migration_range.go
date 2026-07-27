package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gorm.io/gorm"
)

// ApplyDownMigrationsFrom applies every down migration at or above
// targetVersion in descending version order. It mirrors a real migrate-tool
// downgrade, so a migration round-trip test never tries to remove a parent
// schema while a newer migration still references it.
func ApplyDownMigrationsFrom(t *testing.T, db *gorm.DB, targetVersion uint64) {
	t.Helper()
	applyMigrationRange(t, db, targetVersion, ".down.sql", true)
}

// ApplyUpMigrationsFrom reapplies every up migration at or above targetVersion
// in ascending version order. Pair it with ApplyDownMigrationsFrom after the
// target version's legacy/pre-migration assertions have run.
func ApplyUpMigrationsFrom(t *testing.T, db *gorm.DB, targetVersion uint64) {
	t.Helper()
	applyMigrationRange(t, db, targetVersion, ".up.sql", false)
}

func applyMigrationRange(t *testing.T, db *gorm.DB, targetVersion uint64, suffix string, descending bool) {
	t.Helper()
	if targetVersion == 0 {
		t.Fatal("migration range target version must be greater than zero")
	}

	dir, err := migrationsDir()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read migrations dir %s: %v", dir, err)
	}

	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), suffix) {
			continue
		}
		version, err := numericMigrationVersion(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		if version >= targetVersion {
			names = append(names, entry.Name())
		}
	}
	if len(names) == 0 {
		t.Fatalf("no %s migrations found at or above version %d", suffix, targetVersion)
	}
	if err := sortMigrationNames(names); err != nil {
		t.Fatal(err)
	}
	if descending {
		for left, right := 0, len(names)-1; left < right; left, right = left+1, right-1 {
			names[left], names[right] = names[right], names[left]
		}
	}

	for _, name := range names {
		migration, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		if err := db.Exec(string(migration)).Error; err != nil {
			t.Fatalf("apply migration %s: %v", name, err)
		}
	}
}

// ConcatenatedDownMigrationsFrom returns every down migration at or above
// targetVersion, concatenated in descending version order with each file's
// BEGIN/COMMIT wrapper stripped. Tests run the result inside one transaction to
// assert a full teardown's atomicity or its first guard refusal. The set is
// read from the migrations directory rather than hardcoded, so a newer
// migration that adds foreign keys into an older table is always torn down
// first without every test tracking the head version.
func ConcatenatedDownMigrationsFrom(t *testing.T, targetVersion uint64) string {
	t.Helper()
	if targetVersion == 0 {
		t.Fatal("down migration body target version must be greater than zero")
	}

	dir, err := migrationsDir()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read migrations dir %s: %v", dir, err)
	}

	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".down.sql") {
			continue
		}
		version, err := numericMigrationVersion(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		if version >= targetVersion {
			names = append(names, entry.Name())
		}
	}
	if len(names) == 0 {
		t.Fatalf("no .down.sql migrations found at or above version %d", targetVersion)
	}
	if err := sortMigrationNames(names); err != nil {
		t.Fatal(err)
	}
	for left, right := 0, len(names)-1; left < right; left, right = left+1, right-1 {
		names[left], names[right] = names[right], names[left]
	}

	bodies := make([]string, 0, len(names))
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		body := strings.TrimSpace(string(raw))
		body = strings.TrimSpace(strings.TrimPrefix(body, "BEGIN;"))
		bodies = append(bodies, strings.TrimSpace(strings.TrimSuffix(body, "COMMIT;")))
	}
	return strings.Join(bodies, "\n")
}

func numericMigrationVersion(name string) (uint64, error) {
	prefix, _, ok := strings.Cut(name, "_")
	if !ok || prefix == "" {
		return 0, fmt.Errorf("migration %q must start with a numeric version followed by underscore", name)
	}
	version, err := strconv.ParseUint(prefix, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("migration %q has invalid numeric version: %w", name, err)
	}
	return version, nil
}
