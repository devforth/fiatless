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
// This test collects EVERY fee-reservation wording the migrations raise and
// requires the constant to be one of them. A migration that rewords the guard now
// fails here instead of quietly disabling the classifier.
//
// It used to take the LAST wording in version order, which was right for a stream
// where a later migration replaced an earlier one's function. The v1 baseline has no
// supersession — every guard it declares is live at once — so "last" became "last
// textually in version 8", which is a different function's message. Collecting the
// set is correct under both shapes.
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

	live := map[string]string{}
	for _, file := range files {
		body, readErr := os.ReadFile(filepath.Join(dir, file.name))
		if readErr != nil {
			t.Fatalf("read %s: %v", file.name, readErr)
		}
		for _, match := range raise.FindAllStringSubmatch(string(body), -1) {
			live[match[1]] = file.name
		}
	}

	if len(live) == 0 {
		t.Fatal("no migration raises a fee-reservation exception at all; " +
			"either the guard was removed or it was reworded past recognition — " +
			"isSweepFeeCeilingViolation cannot classify anything")
	}
	for message := range live {
		if strings.Contains(message, sweepFeeCeilingMessage) {
			return
		}
	}

	wordings := make([]string, 0, len(live))
	for message, file := range live {
		wordings = append(wordings, "  "+file+": "+strconv.Quote(message))
	}
	sort.Strings(wordings)
	t.Fatalf("sweepFeeCeilingMessage is:\n  %q\nbut no migration raises it. "+
		"isSweepFeeCeilingViolation will not match anything, so a real fee overrun "+
		"will not normalize to ErrSweepFeeExceedsHold.\nThe fee-reservation wordings "+
		"that ARE raised:\n%s",
		sweepFeeCeilingMessage, strings.Join(wordings, "\n"))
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
