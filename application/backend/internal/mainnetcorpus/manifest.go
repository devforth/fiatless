package mainnetcorpus

import (
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
)

const manifestFile = "manifest.json"

// What a recording run chose to ask about, by name, in plain JSON a reviewer can read.
var (
	manifestMu sync.Mutex
	manifest   map[string]json.RawMessage
)

// The value a recording run picked under key: recording, pick runs against the live chain and its answer is kept.
func Subject[T any](t testing.TB, key string, pick func() (T, error)) T {
	t.Helper()
	manifestMu.Lock()
	defer manifestMu.Unlock()
	if manifest == nil {
		manifest = map[string]json.RawMessage{}
		if !recordLive {
			raw, err := os.ReadFile(testdataPath(manifestFile))
			if err != nil {
				t.Fatalf("read the mainnet corpus manifest: %v", err)
			}
			if err := json.Unmarshal(raw, &manifest); err != nil {
				t.Fatalf("decode the mainnet corpus manifest: %v", err)
			}
		}
	}
	var value T
	if raw, ok := manifest[key]; ok {
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatalf("decode the mainnet corpus subject %s: %v", key, err)
		}
		return value
	}
	if !recordLive {
		t.Fatalf("the mainnet corpus manifest has no subject %s; re-record it (see package mainnetcorpus)", key)
	}
	value, err := pick()
	if err != nil {
		t.Fatalf("pick the mainnet corpus subject %s: %v", key, err)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	manifest[key] = raw
	return value
}

func saveManifest() error {
	manifestMu.Lock()
	defer manifestMu.Unlock()
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(testdataPath(manifestFile), append(encoded, '\n'), 0o644); err != nil {
		return fmt.Errorf("write the mainnet corpus manifest: %w", err)
	}
	return nil
}
