package testutil

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A tag moves under a suite: the 18-alpine tag ran 18.3 on one host while deploys ran 18.6. Every server a test,
// script, CI job or the demo stack starts is pinned by digest, and every PostgreSQL 18 one is PostgresImage.
func TestEveryPostgresPinIsTheTestServers(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..")
	var files []string
	for _, pattern := range []string{"scripts/*.sh", "scripts/*/*.sh", "application/frontend/admin-app/*.e2e.ts",
		"application/deploy/local/*.yml", ".github/workflows/*.yml"} {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, matches...)
	}
	if err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".go") {
			files = append(files, path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	image := regexp.MustCompile(`postgres:([0-9][0-9A-Za-z.-]*)(@sha256:[0-9a-f]{64})?`)
	found := 0
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range image.FindAllStringSubmatch(string(text), -1) {
			found++
			switch {
			case match[2] == "":
				t.Errorf("%s: %s is not pinned by digest", file, match[0])
			case strings.HasPrefix(match[1], "18") && match[0] != PostgresImage:
				t.Errorf("%s: %s, want %s", file, match[0], PostgresImage)
			}
		}
	}
	if found < 6 {
		t.Fatalf("found %d postgres images in %d files, want the scripts', the demo stack's and the harness's", found, len(files))
	}
}
