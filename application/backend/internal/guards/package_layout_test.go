package guards

import (
	"bufio"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func modulePath(t *testing.T, backend string) string {
	t.Helper()
	file, err := os.Open(filepath.Join(backend, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		if module, ok := strings.CutPrefix(lines.Text(), "module "); ok {
			return strings.TrimSpace(module)
		}
	}
	t.Fatal("go.mod declares no module")
	return ""
}

// One file per package carries its comment, which opens with "Package <name> " (a command's with its own name).
func TestEveryPackageCommentSaysWhatThePackageIs(t *testing.T) {
	backend := filepath.Dir(testutil.MigrationsDir(t))
	var problems []string
	checked := 0
	err := filepath.WalkDir(backend, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		if path != backend && (entry.Name() == "testdata" || strings.HasPrefix(entry.Name(), ".") ||
			path == filepath.Join(backend, "proto")) {
			return filepath.SkipDir
		}
		files, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		var name string
		var docs []string
		goFiles, testFiles := 0, 0
		for _, file := range files {
			switch {
			case file.IsDir() || !strings.HasSuffix(file.Name(), ".go"):
				continue
			case strings.HasSuffix(file.Name(), "_test.go"):
				testFiles++
				continue
			}
			goFiles++
			parsed, err := parser.ParseFile(token.NewFileSet(), filepath.Join(path, file.Name()), nil,
				parser.PackageClauseOnly|parser.ParseComments)
			if err != nil {
				return err
			}
			name = parsed.Name.Name
			if doc := strings.Join(strings.Fields(parsed.Doc.Text()), " "); doc != "" {
				docs = append(docs, doc)
			}
		}
		if goFiles+testFiles == 0 {
			return nil
		}
		relative, err := filepath.Rel(backend, path)
		if err != nil {
			return err
		}
		checked++
		want := "Package " + name + " "
		if name == "main" {
			want = strings.ToUpper(entry.Name()[:1]) + entry.Name()[1:] + " "
		}
		switch {
		case goFiles == 0:
			problems = append(problems, relative+": only tests, so no file carries the package comment: add a doc.go")
		case len(docs) != 1:
			problems = append(problems, fmt.Sprintf("%s: %d files carry a package comment, want one", relative, len(docs)))
		case !strings.HasPrefix(docs[0], want) || !strings.HasSuffix(docs[0], "."):
			problems = append(problems, fmt.Sprintf("%s: %q is no sentence that opens with %q", relative, docs[0], want))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", backend, err)
	}
	if checked < 120 {
		t.Fatalf("checked %d packages; the walk stopped seeing the tree, so a clean result means nothing", checked)
	}
	if len(problems) > 0 {
		t.Errorf("a package says what it is in one file (a doc.go when only tests hold it):\n%s",
			strings.Join(problems, "\n"))
	}
}

// A stale module path fails silently: depguard's rule matches nothing, every package weighs 30 s in the shards.
func TestEveryToolNamesTheModulePathGoModDeclares(t *testing.T) {
	backend := filepath.Dir(testutil.MigrationsDir(t))
	module := modulePath(t, backend)
	for file, wants := range map[string][]string{
		"gen-proto.sh": {"\nMODULE=" + module + "\n", "\nCORE=$MODULE/pkg/proto/tron/core\n",
			"\nAPI=$MODULE/pkg/proto/tron/api\n", `--go_opt=module="$MODULE"`, `--go-grpc_opt=module="$MODULE"`},
		".golangci.yml": {`- pkg: "` + module + `/internal/"`},
	} {
		body, err := os.ReadFile(filepath.Join(backend, file))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(body), want) {
				t.Errorf("%s does not say %q", file, want)
			}
		}
	}
	weights, err := os.ReadFile(filepath.Join(backend, "..", "..", ".github", "ci", "test-weights.txt"))
	if err != nil {
		t.Fatal(err)
	}
	listed := 0
	for _, line := range strings.Split(strings.TrimSpace(string(weights)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || (fields[1] != module && !strings.HasPrefix(fields[1], module+"/")) {
			t.Errorf("test-weights.txt line %q names no package of %s", line, module)
		}
		listed++
	}
	if listed < 100 {
		t.Fatalf("test-weights.txt lists %d packages; a clean result over so few means nothing", listed)
	}
}

// Database calls per route file today, each known debt: the statement belongs in the ops or provisioning step the
// handler calls. A new one fails here until it is pinned; a count that falls is lowered with it.
var routeDatabaseCalls = map[string]int{
	"internal/routes/assets/routes.go":                   2,
	"internal/routes/blockchains/confirmation_policy.go": 9,
	"internal/routes/blockchains/fee_policy.go":          3,
	"internal/routes/coins/routes.go":                    1,
	"internal/routes/publicapi/payout_fee.go":            1,
	"internal/routes/publicapi/treasury_binding.go":      3,
	"internal/routes/transactions/bitcoin_flow.go":       1,
}

var (
	databaseCall = regexp.MustCompile(
		`\.(Raw|Exec|Transaction|Table|Model|Where|First|Find|Take|Create|Save|Updates?|Delete)\(`)
	keyDerivation = regexp.MustCompile(`\b(CreatePrivateKey|CreateBIP32Key|CreateEd25519PrivateKey|` +
		`NewKeyFromMnemonic|NewKeyFromMasterKey|NewSlip10Master)\(`)
)

// HTTP handlers parse, call one step and answer: no route derives a key, and constants seeds nothing.
func TestRoutesLeaveSQLAndKeysToTheStepsTheyCall(t *testing.T) {
	backend := filepath.Dir(testutil.MigrationsDir(t))
	module := modulePath(t, backend)
	found := map[string]int{}
	walked := 0
	routes := filepath.Join(backend, "internal", "routes")
	err := filepath.WalkDir(routes, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(backend, path)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		walked++
		for number, line := range strings.Split(string(body), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			found[relative] += len(databaseCall.FindAllString(line, -1))
			if keyDerivation.MatchString(line) || strings.Contains(line, `"`+module+`/pkg/wallet"`) {
				t.Errorf("%s:%d derives a key: custody checks belong in provisioning", relative, number+1)
			}
		}
		if found[relative] == 0 {
			delete(found, relative)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the routes: %v", err)
	}
	if walked < 20 {
		t.Fatalf("walked %d route files; the walk stopped seeing the tree, so a clean result means nothing", walked)
	}
	var drift []string
	for file, count := range found {
		if was := routeDatabaseCalls[file]; was != count {
			drift = append(drift, fmt.Sprintf("\t%q: %d, // was %d", file, count, was))
		}
	}
	for file, count := range routeDatabaseCalls {
		if _, ok := found[file]; !ok {
			drift = append(drift, fmt.Sprintf("\t%q: 0, // was %d: drop the pin", file, count))
		}
	}
	if len(drift) > 0 {
		sort.Strings(drift)
		t.Errorf("database calls in route files moved from their pins; a handler calls the ops or provisioning step "+
			"that runs its SQL:\n%s", strings.Join(drift, "\n"))
	}

	seeds, err := filepath.Glob(filepath.Join(backend, "internal", "constants", "*.go"))
	if err != nil || len(seeds) < 3 {
		t.Fatalf("read internal/constants: %d files, %v", len(seeds), err)
	}
	for _, path := range seeds {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, database := range []string{`"gorm.io/gorm"`, `"` + module + `/internal/repositories"`} {
			if !strings.HasSuffix(path, "_test.go") && strings.Contains(string(body), database) {
				t.Errorf("internal/constants/%s imports %s: constants holds values, internal/builtins writes them",
					filepath.Base(path), database)
			}
		}
	}
}
