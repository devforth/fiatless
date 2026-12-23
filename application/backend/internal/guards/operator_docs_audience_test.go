package guards

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The owner's decisions mean nothing to an operator reading the public docs.
var internalAudience = regexp.MustCompile(`(?i)owner's open decisions|escalate it to the owner`)

// The BIP-39 English word list, where the word is one of the 2048.
const bip39WordList = "scripts/release/bip39-english.txt"

// The word named an internal rollout; tests, code and docs name the launch networks or the release instead. Matched
// inside longer words too (a corpus or helper named after it), and spelled in two halves so that this file does not say it.
func TestNoTrackedFileNamesTheOldRollout(t *testing.T) {
	word := "pi" + "lot"
	// The search finds the word where it is, so an empty answer below is a real one.
	if found := trackedLines(t, word, bip39WordList); strings.Count(found, "\n") != 1 {
		t.Fatalf("git grep finds %q in %s, want its one word", found, bip39WordList)
	}
	if found := trackedLines(t, word, ".", ":(exclude)"+bip39WordList); found != "" {
		t.Errorf("tracked files say the word; name the launch networks or the release instead:\n%s", found)
	}
}

// The docs site moved to its own host: nothing links the old one, plain or as a regular expression spells it. Spelled in
// two halves too.
func TestNoTrackedFileNamesTheOldDocsHost(t *testing.T) {
	if found := trackedLines(t, "devforth"+`\\?\.github\\?\.io`, "."); found != "" {
		t.Errorf("tracked files link the old docs host; the docs site is https://fiatless.devforth.io/:\n%s", found)
	}
}

// Every tracked line under the paths that the extended regular expression matches, in any case.
func trackedLines(t *testing.T, expression string, pathspec ...string) string {
	t.Helper()
	args := []string{"-C", repositoryRoot, "grep", "-n", "-I", "-i", "-E", expression, "--"}
	found, err := exec.Command("git", append(args, pathspec...)...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return ""
	}
	if err != nil {
		t.Fatalf("git grep, which needs git and a checkout: %v", err)
	}
	return string(found)
}

func TestOperatorDocsSpeakToOperators(t *testing.T) {
	read := 0
	for _, dir := range []string{"application/deploy", "application/frontend/docs-site", "README.md"} {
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
		t.Fatalf("read %d docs, want the deploy references and the docs site", read)
	}
}
