package testutil

import (
	"errors"
	"path/filepath"
	"runtime"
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
