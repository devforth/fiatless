package evmsweep

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestFeeCeilingMessageStillMatchesTheLiveGuard ties the Go classifier to the
// SQL that raises it.
//
// # Why this test exists
//
// isSweepFeeCeilingViolation can only classify by message text — the guard
// raises ERRCODE 23514, plain check_violation, which every other CHECK in the
// schema also raises. So the Go constant and the SQL string have to agree, and
// nothing structural makes them.
//
// They already disagreed once. The matcher was written against migration 28's
// wording; migrations 33 and 36 each REPLACED the whole function with reworded
// text, and the classifier silently stopped matching. A real fee overrun then
// surfaced as a generic error instead of ErrSweepFeeExceedsHold, so the caller
// could not tell a policy refusal needing an operator from a transient fault.
//
// This test reads the migrations in version order and compares the LAST wording
// — the one a fresh database actually ends up with — against the constant. A
// future migration that rewords the guard now fails here instead of quietly
// disabling the classifier.
func TestFeeCeilingMessageStillMatchesTheLiveGuard(t *testing.T) {
	dir := locateMigrations(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}

	type upFile struct {
		version int
		name    string
	}
	var files []upFile
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".up.sql") {
			continue
		}
		version, convErr := strconv.Atoi(strings.SplitN(entry.Name(), "_", 2)[0])
		if convErr != nil {
			continue
		}
		files = append(files, upFile{version: version, name: entry.Name()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].version < files[j].version })
	if len(files) == 0 {
		t.Fatal("no up-migrations found; this test would pass vacuously")
	}

	// The stable half of the wording. Matching on this rather than on the full
	// message is what lets the test SEE a reword instead of missing the guard
	// entirely and passing.
	raise := regexp.MustCompile(`RAISE EXCEPTION '([^']*fee reservation requires[^']*)'`)

	var liveMessage string
	var liveMigration string
	for _, file := range files {
		body, readErr := os.ReadFile(filepath.Join(dir, file.name))
		if readErr != nil {
			t.Fatalf("read %s: %v", file.name, readErr)
		}
		for _, match := range raise.FindAllStringSubmatch(string(body), -1) {
			liveMessage, liveMigration = match[1], file.name
		}
	}

	if liveMessage == "" {
		t.Fatal("no migration raises a fee-reservation ceiling exception; " +
			"either the guard was removed or it was reworded past recognition — " +
			"isSweepFeeCeilingViolation cannot classify anything")
	}
	if !strings.Contains(liveMessage, sweepFeeCeilingMessage) {
		t.Fatalf("the live guard in %s raises:\n  %q\nbut sweepFeeCeilingMessage is:\n  %q\n"+
			"isSweepFeeCeilingViolation will not match it, so a real fee overrun "+
			"will not normalize to ErrSweepFeeExceedsHold",
			liveMigration, liveMessage, sweepFeeCeilingMessage)
	}
}

// locateMigrations walks up from the test's directory rather than hardcoding a
// depth, so moving this package does not silently skip the check.
func locateMigrations(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("working directory: %v", err)
	}
	for depth := 0; depth < 8; depth++ {
		candidate := filepath.Join(dir, "migrations")
		if info, statErr := os.Stat(candidate); statErr == nil && info.IsDir() {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("could not locate the migrations directory")
	return ""
}
