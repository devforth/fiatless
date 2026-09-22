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

// A response body read with no ceiling: ReadAll, or a decoder handed the body directly.
var unboundedBodyRead = regexp.MustCompile(
	`(io\.ReadAll|json\.NewDecoder)\(\s*(resp|response|res)\.Body\s*\)`)

// All lanes share one process, so one unbounded body from a bad endpoint can stop every chain.
func TestEveryProviderResponseBodyIsBounded(t *testing.T) {
	t.Parallel()
	// Resolved from this file, not the migrations directory, which testutil.MigrationsDirEnv can move.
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
