package guards

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// A join whose separator carries a quote mark: values quoted into SQL text by hand, with nothing escaped.
var quotingJoin = regexp.MustCompile("strings\\.Join\\([^\\n]*,\\s*(\"[^\"\\n]*'[^\"\\n]*\"|`[^`\\n]*'[^`\\n]*`)\\s*\\)")

// sqlfrag's rule: only constants and column or alias names are spliced into SQL; values are bound (= ANY(?::text[])).
func TestNoValueIsQuotedIntoSQLByAJoin(t *testing.T) {
	t.Parallel()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve this test file's path")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(thisFile)))
	for _, sample := range []string{`"'" + strings.Join(values, "', '") + "'"`, "strings.Join(codes, `','`)"} {
		if !quotingJoin.MatchString(sample) {
			t.Fatalf("the pattern misses %s", sample)
		}
	}
	var offenders []string
	for _, tree := range []string{"internal", "pkg"} {
		err := filepath.WalkDir(filepath.Join(root, tree), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			source, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for index, line := range strings.Split(string(source), "\n") {
				if quotingJoin.MatchString(line) {
					relative, _ := filepath.Rel(root, path)
					offenders = append(offenders, relative+":"+strconv.Itoa(index+1)+": "+strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", tree, err)
		}
	}
	if len(offenders) > 0 {
		t.Fatalf("values quoted into SQL by a join:\n  %s\nBind them as one text[] (sqlfrag.TextArray, = ANY(?::text[])).",
			strings.Join(offenders, "\n  "))
	}
}
