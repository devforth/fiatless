package schemahead

import (
	"os"
	"strconv"
	"testing"
)

// TestVersionMatchesTheMigrationsDirectoryIndependently pins Version to the
// migrations actually on disk.
//
// Every readiness test arm (internal/server/readiness_test.go) is written
// relative to Version itself -- Version, Version-1, Version+1 -- so those
// tests are self-consistent for whatever value Version happens to hold;
// nothing in them anchors it to the migration source. A build that decoupled
// Version from migrations/ -- a wrong constant, a dropped loop, anything --
// would still pass every one of them, reject a correctly-versioned database,
// and the API would never start, with zero test coverage catching it.
//
// This scan deliberately shares no code with highestEmbeddedVersion: it
// reads the real directory from disk (os.ReadDir) rather than the compiled-in
// embed.FS, and parses filenames with a hand-rolled digit scan rather than
// calling into this package or reusing its strings.Cut/ParseUint shape.
// Calling the function under test, or factoring out a helper both sides
// call, would make this test agree with a bug in that function by
// construction -- which is exactly what "independent" rules out.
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
