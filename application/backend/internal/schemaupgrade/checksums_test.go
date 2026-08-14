package schemaupgrade

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// checksumManifest is the file that makes "migrations are frozen" enforceable
// instead of a comment. It sits next to the migrations so an edit to a frozen
// file and the manifest line it moves land in the same diff, in front of the
// same reviewer.
const checksumManifest = "CHECKSUMS.txt"

// TestMigrationChecksumsAreFrozen fails when a migration file's content changes
// and when a migration file exists with no manifest entry.
//
// Both directions are needed. Checking only the listed files lets a new
// migration ship unrecorded; checking only that every file is listed lets an
// applied one be edited in place, which is exactly how migrations 4, 14 and 44
// produced two different schemas under one version number.
func TestMigrationChecksumsAreFrozen(t *testing.T) {
	dir := testutil.MigrationsDir(t)
	manifestPath := filepath.Join(dir, checksumManifest)

	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read migration checksum manifest %s: %v", manifestPath, err)
	}

	recorded := make(map[string]string)
	for lineNumber, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// `sha256sum` output: "<hex>  <name>". Two spaces, binary marker absent.
		digest, name, ok := strings.Cut(line, "  ")
		if !ok {
			t.Fatalf("%s line %d is not sha256sum output: %q", checksumManifest, lineNumber+1, line)
		}
		name = strings.TrimSpace(name)
		if previous, exists := recorded[name]; exists {
			t.Fatalf("%s records %s twice (%s and %s)", checksumManifest, name, previous, digest)
		}
		recorded[name] = strings.TrimSpace(digest)
	}
	if len(recorded) == 0 {
		t.Fatalf("%s records no migrations; it cannot freeze anything", checksumManifest)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read migrations dir %s: %v", dir, err)
	}
	onDisk := make(map[string]struct{})
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		onDisk[entry.Name()] = struct{}{}
	}
	if len(onDisk) == 0 {
		t.Fatalf("no migration files found in %s", dir)
	}

	for name, want := range recorded {
		if _, present := onDisk[name]; !present {
			t.Errorf("%s records %s but that file is gone; a recorded migration may not be deleted, "+
				"because a deployed database has already applied it", checksumManifest, name)
			continue
		}
		got, err := fileDigest(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("hash migration %s: %v", name, err)
		}
		if got != want {
			t.Errorf("migration %s changed after it was recorded\n"+
				"  recorded: %s\n"+
				"  on disk:  %s\n"+
				"An applied version is immutable: `migrate up` never re-runs it, so editing this file "+
				"gives an upgraded database a different schema from a fresh one under the same version "+
				"number. Add a forward migration instead, at the next free version. If this file is genuinely "+
				"unreleased, update its line in %s in the same commit.",
				name, want, got, checksumManifest)
		}
	}

	var unrecorded []string
	for name := range onDisk {
		if _, present := recorded[name]; !present {
			unrecorded = append(unrecorded, name)
		}
	}
	if len(unrecorded) > 0 {
		sort.Strings(unrecorded)
		t.Errorf("migration(s) with no checksum entry: %s\n"+
			"Record them so a later in-place edit is visible:\n"+
			"  cd application/backend/migrations && sha256sum $(ls *.sql | sort -t_ -k1 -n)",
			strings.Join(unrecorded, ", "))
	}
}

func fileDigest(path string) (string, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}
