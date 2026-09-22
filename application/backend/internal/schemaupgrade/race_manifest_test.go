package schemaupgrade

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// Without -race, go test says nothing about data races, so every package whose tests spawn goroutines
// must be in a CI race step. Limit: a package counts as covered even when its step has a -run filter.
func TestEveryConcurrentPackageIsRaceTested(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test's own file")
	}
	backend := filepath.Join(filepath.Dir(thisFile), "..", "..")

	concurrent := map[string]int{}
	walked := 0
	err := filepath.Walk(filepath.Join(backend, "internal"),
		func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(path, "_test.go") {
				return err
			}
			walked++
			file, parseErr := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if parseErr != nil {
				return nil
			}
			spawns := 0
			ast.Inspect(file, func(n ast.Node) bool {
				if _, isGo := n.(*ast.GoStmt); isGo {
					spawns++
				}
				return true
			})
			if spawns == 0 {
				return nil
			}
			relative, relErr := filepath.Rel(backend, filepath.Dir(path))
			if relErr != nil {
				return relErr
			}
			concurrent["./"+filepath.ToSlash(relative)] += spawns
			return nil
		})
	if err != nil {
		t.Fatalf("walk the test tree: %v", err)
	}
	if walked < 400 || len(concurrent) < 10 {
		t.Fatalf("walked %d test files and found %d concurrent packages; the walk "+
			"stopped seeing the tree, so a clean result means nothing",
			walked, len(concurrent))
	}

	workflow := filepath.Join(backend, "..", "..", ".github", "workflows", "ci.yml")
	body, err := os.ReadFile(workflow)
	if err != nil {
		t.Fatalf("read the CI workflow: %v", err)
	}
	raced := racedPackages(string(body))
	if len(raced) < 10 {
		t.Fatalf("found %d packages in -race steps of %s; the workflow parse "+
			"stopped working, so a clean result means nothing", len(raced), workflow)
	}

	var missing []string
	for pkg := range concurrent {
		if !raced[pkg] {
			missing = append(missing, pkg)
		}
	}
	sort.Strings(missing)
	for _, pkg := range missing {
		t.Errorf("%s has %d goroutine-spawning statements in its tests and no "+
			"-race step runs it, so it is unchecked for data races. Add it to a "+
			"race job in .github/workflows/ci.yml, or say in a comment there why "+
			"it does not belong.", pkg, concurrent[pkg])
	}
}

// Race steps use YAML folded scalars, so packages appear as ordinary words. The ./ is load-bearing:
// a race step's comment names internal/withdrawalreaper, which is deliberately not raced.
var goPackage = regexp.MustCompile(`\./internal/[A-Za-z0-9._/-]+`)

// Splitting on "- name:" approximates steps; over-collecting is safe, as a path must appear in a -race step.
func racedPackages(workflow string) map[string]bool {
	packages := map[string]bool{}
	for _, block := range strings.Split(workflow, "- name:") {
		if !strings.Contains(block, "-race") {
			continue
		}
		for _, match := range goPackage.FindAllString(block, -1) {
			packages[match] = true
		}
	}
	return packages
}
