package testutil

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// An image reference: a digit or one of the image's word tags after the colon, so postgres:postgres (a chown's user
// and group) and a DSN are not one.
var postgresImageRef = regexp.MustCompile(`postgres:((?:[0-9]|latest|alpine|bookworm|trixie|bullseye)[0-9A-Za-z._-]*)(@sha256:[0-9a-f]{64})?`)

// A tag that names its PostgreSQL minor and its Alpine release; 19-alpine, 19.0-alpine or latest move.
var exactPostgresRelease = regexp.MustCompile(`^([0-9]+)\.[0-9]+-alpine[0-9]+\.[0-9]+$`)

// fiatless migrate and the api refuse an older server, so only a test of that refusal starts one.
const oldestAdmittedPostgresMajor = 19

// The image references in one file's text, and what is wrong with each; file is relative to the repository root.
func postgresPinProblems(file, text string) (pins int, problems []string) {
	for _, match := range postgresImageRef.FindAllStringSubmatch(text, -1) {
		pins++
		image, release := "postgres:"+match[1]+match[2], exactPostgresRelease.FindStringSubmatch(match[1])
		switch {
		case match[2] == "":
			problems = append(problems, fmt.Sprintf("%s: %s is not pinned by digest", file, image))
		case release == nil:
			problems = append(problems, fmt.Sprintf("%s: %s names a tag that moves, not a minor and an Alpine release", file, image))
		case majorBelow(release[1], oldestAdmittedPostgresMajor) && strings.HasSuffix(file, "_test.go"):
		case image != PostgresImage:
			problems = append(problems, fmt.Sprintf("%s: %s, want %s", file, image, PostgresImage))
		}
	}
	return pins, problems
}

func majorBelow(major string, oldest int) bool {
	n, err := strconv.Atoi(major)
	return err == nil && n < oldest
}

// A tag moves under a suite: the 18-alpine tag ran 18.3 on one host while deploys ran 18.6. Every server a test,
// script or CI job starts is PostgresImage, pinned by digest, and so are the image's embedded server and the demo stack.
func TestEveryPostgresPinIsTheTestServers(t *testing.T) {
	root := repositoryFile(t)
	var files []string
	for _, pattern := range []string{"scripts/*.sh", "scripts/*/*.sh", ".github/ci/*.sh",
		"application/frontend/admin-app/src/*.e2e.ts", "application/deploy/Dockerfile", "application/deploy/local/*.yml",
		".github/workflows/*.yml"} {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, matches...)
	}
	if err := filepath.WalkDir(filepath.Join(root, "application", "backend"), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".go") {
			files = append(files, path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		relative, err := filepath.Rel(root, file)
		if err != nil {
			t.Fatal(err)
		}
		pins, problems := postgresPinProblems(filepath.ToSlash(relative), string(text))
		found += pins
		for _, problem := range problems {
			t.Error(problem)
		}
	}
	if found < 6 {
		t.Fatalf("found %d postgres images in %d files, want the scripts', the demo stack's and the harness's", found, len(files))
	}
}

// Each rule of the check, on a reference that breaks it and on the ones it lets through.
func TestThePinCheckRefusesATagThatMovesAndAnotherRelease(t *testing.T) {
	// Split, so this file's own text holds no pin the check above would read.
	ref := func(tag string) string { return "postgres" + ":" + tag }
	digest := "@sha256:" + strings.Repeat("0a", 32)
	for _, c := range []struct{ file, text, problem string }{
		{"scripts/test-postgres.sh", "docker run " + PostgresImage + " -c x", ""},
		{"scripts/test-postgres.sh", "docker run " + ref("19.0-alpine3.24") + " -c x", "is not pinned by digest"},
		{"scripts/test-postgres.sh", "docker run " + ref("latest"), "is not pinned by digest"},
		{"scripts/test-postgres.sh", "docker run " + ref("19-alpine") + digest, "names a tag that moves"},
		{"scripts/test-postgres.sh", "docker run " + ref("19.0-alpine") + digest, "names a tag that moves"},
		{"scripts/test-postgres.sh", "docker run " + ref("alpine3.24") + digest, "names a tag that moves"},
		{"scripts/test-postgres.sh", "docker run " + ref("18.7-alpine3.24") + digest, ", want " + PostgresImage},
		{".github/workflows/ci.yml", "image: " + ref("19.0-alpine3.24") + digest, ", want " + PostgresImage},
		{"application/frontend/admin-app/src/x.e2e.ts", `"` + ref("18.7-alpine3.24") + digest + `"`, ", want " + PostgresImage},
		{"application/deploy/local/compose.yml", "image: " + ref("18.7-alpine3.24") + digest, ", want " + PostgresImage},
		{"application/deploy/Dockerfile", "FROM " + ref("18.7-alpine3.24") + digest + " AS postgres", ", want " + PostgresImage},
		{"application/deploy/local/compose.yml", "image: " + ref("18-alpine") + digest, "names a tag that moves"},
		{"application/backend/internal/x/old_server_test.go", `"` + ref("17.12-alpine3.24") + digest + `"`, ""},
		{"application/backend/internal/x/old_server_test.go", `"` + ref("18.7-alpine3.24") + digest + `"`, ""},
		{"application/backend/internal/x/old_server.go", `"` + ref("18.7-alpine3.24") + digest + `"`, ", want " + PostgresImage},
		{"scripts/a.sh", "chown postgres:postgres /x; psql postgres://postgres:p@db/x", ""},
	} {
		_, problems := postgresPinProblems(c.file, c.text)
		got := strings.Join(problems, "\n")
		if c.problem == "" && got != "" || c.problem != "" && (len(problems) != 1 || !strings.Contains(got, c.problem)) {
			t.Errorf("%s: %q: got %q, want %q", c.file, c.text, got, c.problem)
		}
	}
	if pins, _ := postgresPinProblems("scripts/a.sh", "chown postgres:postgres /x; psql postgres://postgres:p@db/x"); pins != 0 {
		t.Errorf("a chown and a DSN read as %d images, want none", pins)
	}
}
