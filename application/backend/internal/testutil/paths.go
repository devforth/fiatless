package testutil

import (
	"errors"
	"os"
	"path/filepath"
)

// Read at start, before a test can change directory. A build with -trimpath has no source paths to use instead.
var startDir, _ = os.Getwd()

// backendDir is the Go module's folder, found upwards from the package under test.
func backendDir() (string, error) {
	for dir := startDir; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
	}
	return "", errors.New("resolve backend path: no go.mod above " + startDir)
}
