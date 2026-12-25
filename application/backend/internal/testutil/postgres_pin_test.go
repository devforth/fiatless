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

// The text of each file that names a PostgreSQL image, by its path in the repository.
func postgresFiles(t *testing.T) map[string]string {
	t.Helper()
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
	texts := map[string]string{}
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		relative, err := filepath.Rel(root, file)
		if err != nil {
			t.Fatal(err)
		}
		texts[filepath.ToSlash(relative)] = string(text)
	}
	return texts
}

// A tag moves under a suite: the 18-alpine tag ran 18.3 on one host while deploys ran 18.6. Every server a test,
// script or CI job starts is PostgresImage, pinned by digest, and so are the image's embedded server and the demo stack.
func TestEveryPostgresPinIsTheTestServers(t *testing.T) {
	files, found := postgresFiles(t), 0
	for file, text := range files {
		pins, problems := postgresPinProblems(file, text)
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

// A container a script or an e2e harness starts, continuation lines included, or a workflow's service container.
var startedContainer = regexp.MustCompile(`docker (?:run|create) (?:[^\\\n]|\\[\s\S])*|docker\(\s*"(?:run|create)"[^;]*;|image: postgres:.*`)

var dataInMemory = regexp.MustCompile(`--tmpfs /var/lib/postgresql\S* .*--memory (\S+) --memory-swap (\S+) `)

// The PostgreSQL servers one file starts (the image needs POSTGRES_PASSWORD), and those whose data can reach the disk.
func postgresOnDisk(file, text string) (servers int, problems []string) {
	if strings.HasSuffix(file, ".go") {
		for _, call := range strings.Split(text, "postgres.Run(")[1:] {
			servers++
			if call, _, _ = strings.Cut(call, "\n\tif err"); !strings.Contains(call, "InMemory(") {
				problems = append(problems, file+": a server without testutil.InMemory: "+call)
			}
		}
		return servers, problems
	}
	for _, command := range startedContainer.FindAllString(text, -1) {
		if !strings.Contains(command, "POSTGRES_PASSWORD") && !strings.HasPrefix(command, "image:") {
			continue
		}
		servers++
		words := strings.Join(strings.FieldsFunc(command, func(r rune) bool { return strings.ContainsRune(" \t\n\\\"',()", r) }), " ")
		if limits := dataInMemory.FindStringSubmatch(words); limits == nil || limits[1] != limits[2] {
			problems = append(problems, file+": a server without its data on a tmpfs and --memory equal to --memory-swap: "+words)
		}
	}
	return servers, problems
}

// Three tests with their data on the disk wrote 184 GB to an SSD in two hours. The demo stack keeps its data.
func TestEveryTestPostgresKeepsItsDataInMemory(t *testing.T) {
	found := 0
	for file, text := range postgresFiles(t) {
		if strings.HasPrefix(file, "application/deploy/") {
			continue
		}
		servers, problems := postgresOnDisk(file, text)
		found += servers
		for _, problem := range problems {
			t.Error(problem)
		}
	}
	if found < 8 {
		t.Errorf("found %d servers, want the harness's, the tests', the scripts' and the console e2e's", found)
	}
	// Split, so this file's own text starts no server.
	run, start := "tcpostgres"+".Run(ctx, image,\n", "docker"+" run -d -e POSTGRES_PASSWORD=x \\\n    "
	for _, c := range []struct {
		file, text string
		kept       bool
	}{
		{"a_test.go", run + "\t\ttestutil.InMemory(image))\n\tif err", true},
		{"a_test.go", run + "\t\ttcpostgres.WithUsername(\"u\"))\n\tif err != nil // InMemory(", false},
		{"a.sh", start + "--tmpfs /var/lib/postgresql:rw --memory 8g --memory-swap 8g i\n", true},
		{"a.sh", start + "--tmpfs /var/lib/postgresql:rw --memory 8g --memory-swap 9g i\n", false},
		{"a.sh", start + "--tmpfs /var/lib/postgresql:rw i\n--memory 8g --memory-swap 8g ", false},
		{"a.sh", start + "--memory 8g --memory-swap 8g i\n", false},
	} {
		if servers, problems := postgresOnDisk(c.file, c.text); servers != 1 || (len(problems) == 0) != c.kept {
			t.Errorf("%q: %d servers, problems %q", c.text, servers, problems)
		}
	}
}
