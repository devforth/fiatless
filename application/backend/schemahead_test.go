package schemahead

import (
	"os"
	"strconv"
	"testing"
)

// Shares no code with highestEmbeddedVersion on purpose, or it would agree with its bugs.
func TestVersionMatchesTheMigrationsDirectoryIndependently(t *testing.T) {
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations directory: %v", err)
	}

	var independentHighest uint64
	seen := 0
	for _, entry := range entries {
		name := entry.Name()
		digits := 0
		for digits < len(name) && name[digits] >= '0' && name[digits] <= '9' {
			digits++
		}
		if digits == 0 || digits == len(name) || name[digits] != '_' {
			continue // CHECKSUMS.txt, or anything else with no "<digits>_" prefix
		}
		version, err := strconv.ParseUint(name[:digits], 10, 64)
		if err != nil {
			t.Fatalf("migration file %q has a numeric-looking prefix that failed to parse: %v", name, err)
		}
		seen++
		if version > independentHighest {
			independentHighest = version
		}
	}
	if seen == 0 {
		t.Fatal("no numbered migration files found on disk; this test would pass vacuously")
	}

	if Version != independentHighest {
		t.Fatalf("schemahead.Version = %d, but the highest version actually present in "+
			"migrations/ is %d -- the embedded head has decoupled from the migration source",
			Version, independentHighest)
	}
}
