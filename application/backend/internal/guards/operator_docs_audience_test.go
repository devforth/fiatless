package guards

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The project's internal pilot and its owner's decisions mean nothing to an operator reading the public docs.
var internalAudience = regexp.MustCompile(`(?i)\bpilot\b|owner's open decisions|escalate it to the owner`)

func TestOperatorDocsSpeakToOperators(t *testing.T) {
	read := 0
	for _, dir := range []string{"docs", "application/deploy", "application/frontend/docs-site", "README.md"} {
		err := filepath.WalkDir(filepath.Join(repositoryRoot, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".md") && !strings.HasSuffix(path, ".reference") {
				return nil
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			read++
			for number, line := range strings.Split(string(body), "\n") {
				if match := internalAudience.FindString(line); match != "" {
					t.Errorf("%s:%d says %q: name what this release or checklist covers instead", path, number+1, match)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if read < 20 {
		t.Fatalf("read %d docs, want the runbooks, the deploy references and the docs site", read)
	}
}
