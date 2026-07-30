package schemaupgrade

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// unboundedBodyRead matches a response body read with no ceiling on it. Both
// shapes appear in this repository: ReadAll into a buffer, and a streaming
// decoder handed the body directly.
var unboundedBodyRead = regexp.MustCompile(
	`(io\.ReadAll|json\.NewDecoder)\(\s*(resp|response|res)\.Body\s*\)`)

// TestEveryProviderResponseBodyIsBounded keeps the ceilings from rotting.
//
// Every chain client in this deployment talks to a node or an indexer over
// HTTP, and an unbounded read means one endpoint — compromised, misconfigured,
// or simply returning a log file instead of JSON — is buffered into memory
// until the process dies. That is not one lane failing: the scanner, the
// history worker, the withdrawal lane and the consolidation lane share a
// process, so an unbounded body on any of them stops deposits and payouts on
// every chain at once.
//
// Four clients were unbounded when this guard was written, including the
// canonical XRPL scanner and the Solana node every Solana lane speaks through.
// A grep is a blunt instrument, but it is the only thing that catches the FIFTH
// one — a new client added months from now by someone who never read this.
func TestEveryProviderResponseBodyIsBounded(t *testing.T) {
	t.Parallel()
	// The backend module root, resolved from THIS FILE rather than from the
	// migrations directory. Migrations do normally sit beside internal/ and pkg/,
	// but that directory is overridable (testutil.MigrationsDirEnv), and when it
	// points somewhere else this walked a tree that does not exist and failed with
	// "lstat .../internal: no such file or directory" — a source-tree guard
	// collapsing because of where the SQL happened to be.
	//
	// This file is at <root>/internal/schemaupgrade/, which is true regardless.
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve this test file's path")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
	for _, tree := range []string{"internal", "pkg"} {
		if info, err := os.Stat(filepath.Join(root, tree)); err != nil || !info.IsDir() {
			t.Fatalf("%s is not the backend root: %s/%s is missing", root, root, tree)
		}
	}
	var offenders []string
	for _, tree := range []string{"internal", "pkg"} {
		err := filepath.WalkDir(filepath.Join(root, tree), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") ||
				strings.HasSuffix(path, "_test.go") {
				return nil
			}
			source, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			for index, line := range strings.Split(string(source), "\n") {
				if unboundedBodyRead.MatchString(line) {
					relative, _ := filepath.Rel(root, path)
					offenders = append(offenders,
						relative+":"+strconv.Itoa(index+1)+": "+strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", tree, err)
		}
	}
	if len(offenders) > 0 {
		t.Fatalf("response bodies read without a ceiling:\n  %s\n"+
			"Wrap the body in io.LimitReader with a named maximum, as every other "+
			"client here does.", strings.Join(offenders, "\n  "))
	}
}
