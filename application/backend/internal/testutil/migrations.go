package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"gorm.io/gorm"
)

// ApplyMigrations runs every *.up.sql migration, in version order, against db.
// It mirrors the `migrate ... up` step from deploy/init-db.sh but runs
// in-process so tests need no external migrate tooling.
func ApplyMigrations(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := applyMigrations(db); err != nil {
		t.Fatal(err)
	}
}

// applyMigrations is the error-returning core of ApplyMigrations, usable from
// one-time setup paths (e.g. TestMain) that have no *testing.T.
func applyMigrations(db *gorm.DB) error {
	dir, err := migrationsDir()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read migrations dir %s: %w", dir, err)
	}

	var upFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".up.sql") {
			upFiles = append(upFiles, e.Name())
		}
	}
	// Files are version-prefixed (1_, 2_, ...), so a lexical sort applies them
	// in order for the single-digit range currently in the repo.
	sort.Strings(upFiles)

	for _, name := range upFiles {
		sqlBytes, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		if err := db.Exec(string(sqlBytes)).Error; err != nil {
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
	}
	return nil
}

func migrationsDir() (string, error) {
	base, err := backendDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "migrations")
	info, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("migrations directory %q is not accessible: %w", dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("migrations path %q is not a directory", dir)
	}
	return dir, nil
}
