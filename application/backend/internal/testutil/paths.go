package testutil

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// backendDir resolves the application/backend directory relative to this source
// file, so path lookups work regardless of which package's tests are running.
func backendDir() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("resolve backend path: caller information is unavailable")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..")), nil
}

func backendPath(t *testing.T, elem ...string) string {
	t.Helper()

	base, err := backendDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(append([]string{base}, elem...)...))
}

func requirePath(t *testing.T, path, label string, wantDir bool) string {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("%s %q is not accessible: %v", label, path, err)
	}
	if info.IsDir() != wantDir {
		if wantDir {
			t.Fatalf("%s %q is not a directory", label, path)
		}
		t.Fatalf("%s %q is a directory", label, path)
	}
	return path
}
