package guards

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// A review round or a reviewer's finding id, the test bench, a path on the author's machine or an owner's dated note:
// nothing a reader of the public repository can open. Spelled so that this file matches none of it.
var privateReference = regexp.MustCompile(`\b[Rr]ound [0-9]+\b|\b[Rr][0-9]{2}[A-Z]?-[A-Z]|\b[Cc]odex\b|\bnile2\b|` +
	`\bevidence[/][\w.-]+|~[/]\.claude|[Oo]wner,? ([0-9]{1,2}-[0-9]{2}|round)\b`)

func TestTheRepositoryCitesNothingPrivate(t *testing.T) {
	found, read := citations(t, repositoryRoot, "application", "scripts", ".github", "README.md", "CONTRIBUTING.md",
		"Makefile", ".env.example")
	for _, citation := range found {
		t.Errorf("%s: keep the rule the line states and drop the reference", citation)
	}
	if read < 2000 {
		t.Fatalf("read %d files; the walk lost the repository", read)
	}
}

// The guard reads what git would commit, a new file too, and never what the repository ignores: a local build's output
// or an installed package is no file of it.
func TestPrivateReferencesAreSoughtInTheRepositorysOwnFiles(t *testing.T) {
	repo := t.TempDir()
	cite := "ni" + "le2\n"
	for path, body := range map[string]string{".gitignore": "spa_tmp/\n", "app/tracked.txt": cite, "app/new.txt": cite,
		"app/spa_tmp/framework.ts": cite} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", ".gitignore", "app/tracked.txt"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	found, read := citations(t, repo, "app")
	if want := []string{`app/new.txt:1 cites "` + strings.TrimSpace(cite) + `"`,
		`app/tracked.txt:1 cites "` + strings.TrimSpace(cite) + `"`}; read != 2 || !slices.Equal(found, want) {
		t.Errorf("read %d files and found %q, want the tracked and the new file's citations: %q", read, found, want)
	}
}

// Each line of the repository's own files under paths, tracked or new and not ignored, that cites something private,
// and how many files it read.
func citations(t *testing.T, root string, paths ...string) (found []string, read int) {
	t.Helper()
	listed, err := exec.Command("git", append([]string{"-C", root, "ls-files", "-z", "--cached", "--others",
		"--exclude-standard", "--"}, paths...)...).Output()
	if err != nil {
		t.Fatalf("git ls-files, which needs git and a checkout: %v", err)
	}
	for path := range strings.SplitSeq(strings.TrimSuffix(string(listed), "\x00"), "\x00") {
		if path == "" || strings.HasSuffix(path, ".gz") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(root, path))
		// A file deleted but not yet staged, or a submodule, which is another project's text.
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.EISDIR) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if bytes.IndexByte(body, 0) >= 0 {
			continue
		}
		read++
		for number, line := range strings.Split(string(body), "\n") {
			if match := privateReference.FindString(line); match != "" {
				found = append(found, fmt.Sprintf("%s:%d cites %q", path, number+1, match))
			}
		}
	}
	slices.Sort(found)
	return found, read
}
