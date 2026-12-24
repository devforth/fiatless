package mainnetcorpus

import (
	"encoding/json"
	"os"
	"sync"
	"testing"
)

const manifestFile = "manifest.json"

// What the corpus was recorded about, by name, in plain JSON a reviewer can read.
var (
	manifestMu sync.Mutex
	manifest   map[string]json.RawMessage
)

// The block, transaction or holder the corpus was recorded about under key.
func Subject[T any](t testing.TB, key string) T {
	t.Helper()
	manifestMu.Lock()
	defer manifestMu.Unlock()
	if manifest == nil {
		raw, err := os.ReadFile(testdataPath(manifestFile))
		if err != nil {
			t.Fatalf("read the mainnet corpus manifest: %v", err)
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			t.Fatalf("decode the mainnet corpus manifest: %v", err)
		}
	}
	var value T
	raw, ok := manifest[key]
	if !ok {
		t.Fatalf("the mainnet corpus manifest has no subject %s (see package mainnetcorpus)", key)
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode the mainnet corpus subject %s: %v", key, err)
	}
	return value
}
