package testutil

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A container removed without -v leaves the postgres image's anonymous volume behind: 40-100 MB a run, and the
// shared host's disk filled during round 25. Every removal a script or an e2e harness runs takes its volume.
func TestEveryScriptedContainerRemovalTakesItsVolume(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..")
	var files []string
	for _, pattern := range []string{"scripts/*.sh", "scripts/*/*.sh", "application/frontend/admin-app/src/*.e2e.ts"} {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, matches...)
	}
	if len(files) < 3 {
		t.Fatalf("found %v, want the scripts and the e2e harness", files)
	}
	removal := regexp.MustCompile(`docker\(?"?\s*rm\b"?((?:,?\s+"?-[a-zA-Z]+"?)*)`)
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, found := range removal.FindAllStringSubmatch(string(text), -1) {
			if !strings.Contains(found[1], "v") {
				t.Errorf("%s: %q removes a container without -v, leaving its anonymous volume", file, found[0])
			}
		}
	}
}
