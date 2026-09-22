package testutil

import (
	"errors"
	"path/filepath"
	"runtime"
)

func backendDir() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("resolve backend path: caller information is unavailable")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..")), nil
}
