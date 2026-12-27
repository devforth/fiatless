package testutil

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// An image reference: a digit or one of the image's word tags after the colon, so postgres:postgres (a chown's user
// and group) and a DSN are not one.
var postgresImageRef = regexp.MustCompile(`postgres:(?:[0-9]|latest|alpine|bookworm|trixie|bullseye)[0-9A-Za-z._-]*(?:@sha256:[0-9a-f]{64})?`)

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
// script or CI job starts is PostgresImage, and so are the image's embedded server and the demo stack; a test of a
// refusal may start another release, by its digest.
func TestEveryPostgresPinIsTheTestServers(t *testing.T) {
	if !strings.Contains(PostgresImage, "@sha256:") || postgresImageRef.FindString(PostgresImage) != PostgresImage {
		t.Errorf("PostgresImage %s is not pinned by its digest", PostgresImage)
	}
	found := 0
	for file, text := range postgresFiles(t) {
		for _, image := range postgresImageRef.FindAllString(text, -1) {
			found++
			if image != PostgresImage && !(strings.HasSuffix(file, "_test.go") && strings.Contains(image, "@sha256:")) {
				t.Errorf("%s: %s, want %s", file, image, PostgresImage)
			}
		}
	}
	if found < 6 {
		t.Fatalf("found %d postgres images, want the scripts', the demo stack's and the harness's", found)
	}
}

// A container a script or an e2e harness starts, continuation lines included, or a workflow's service container.
var startedContainer = regexp.MustCompile(`docker (?:run|create) (?:[^\\\n]|\\[\s\S])*|docker\(\s*"(?:run|create)"[^;]*;|image: postgres:.*`)

var dataInMemory = regexp.MustCompile(`--tmpfs /var/lib/postgresql(?::\S*)? .*--memory (\S+) --memory-swap (\S+) `)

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
	if found < 7 {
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
		{"a.sh", start + "--tmpfs /var/lib/postgresql-wal:rw --memory 8g --memory-swap 8g i\n", false},
	} {
		if servers, problems := postgresOnDisk(c.file, c.text); servers != 1 || (len(problems) == 0) != c.kept {
			t.Errorf("%q: %d servers, problems %q", c.text, servers, problems)
		}
	}
}
