package testutil

import (
	"testing"
)

func MigrationsDir(t *testing.T) string {
	t.Helper()

	dir, err := migrationsDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
