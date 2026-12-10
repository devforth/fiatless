package guards

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A review round or a reviewer's finding id, the test bench, a path on the author's machine or an owner's dated note:
// nothing a reader of the public repository can open. Spelled so that this file matches none of it.
var privateReference = regexp.MustCompile(`\b[Rr]ound [0-9]+\b|\b[Rr][0-9]{2}[A-Z]?-[A-Z]|\b[Cc]odex\b|\bnile2\b|` +
	`\bevidence[/][\w.-]+|~[/]\.claude|[Oo]wner,? ([0-9]{1,2}-[0-9]{2}|round)\b`)

// Built output and installed packages are no file of this repository.
var untrackedDirs = map[string]bool{"node_modules": true, "dist": true, "cache": true, ".temp": true, ".git": true}

func TestTheRepositoryCitesNothingPrivate(t *testing.T) {
	read := 0
	for _, root := range []string{"application", "scripts", ".github", "README.md", "CONTRIBUTING.md", "Makefile",
		".env.example"} {
		err := filepath.WalkDir(filepath.Join(repositoryRoot, root), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				// A checked-out submodule (its .git is a file) is another project's text.
				if _, err := os.Stat(filepath.Join(path, ".git")); untrackedDirs[entry.Name()] || err == nil {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(path, ".gz") {
				return nil
			}
			body, err := os.ReadFile(path)
			if err != nil || bytes.IndexByte(body, 0) >= 0 {
				return err
			}
			read++
			where, _ := filepath.Rel(repositoryRoot, path)
			for number, line := range strings.Split(string(body), "\n") {
				if match := privateReference.FindString(line); match != "" {
					t.Errorf("%s:%d cites %q: keep the rule the line states and drop the reference", where, number+1, match)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if read < 2000 {
		t.Fatalf("read %d files; the walk lost the repository", read)
	}
}
