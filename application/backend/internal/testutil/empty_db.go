package testutil

import (
	"testing"
)

// MigrationsDir returns the absolute path of the backend migrations directory.
func MigrationsDir(t *testing.T) string {
	t.Helper()

	dir, err := migrationsDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
