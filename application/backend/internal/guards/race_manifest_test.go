package guards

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
	err := filepath.Walk(backend,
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
				switch n := n.(type) {
				case *ast.GoStmt:
					spawns++
				case *ast.CallExpr:
					// wg.Go and an errgroup's g.Go start a goroutine as a go statement does.
					if selector, ok := n.Fun.(*ast.SelectorExpr); ok && selector.Sel.Name == "Go" && len(n.Args) == 1 {
						spawns++
					}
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

// A race step's -run pattern names its tests by hand, so a test renamed, deleted or moved to a package the step does not
// list drops out of it silently: two names had matched nothing since the admission tests were reworked.
func TestEveryRaceStepRunNamesATest(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test's own file")
	}
	backend := filepath.Join(filepath.Dir(thisFile), "..", "..")
	body, err := os.ReadFile(filepath.Join(backend, "..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatalf("read the CI workflow: %v", err)
	}
	checked := 0
	for block := range strings.SplitSeq(string(body), "- name:") {
		run := raceRunPattern.FindStringSubmatch(block)
		if run == nil || !strings.Contains(block, "-race") {
			continue
		}
		declared := map[string]bool{}
		for _, pkg := range runPackage.FindAllString(block, -1) {
			files, err := filepath.Glob(filepath.Join(backend, pkg, "*_test.go"))
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range files {
				file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
				if err != nil {
					t.Fatalf("parse %s: %v", path, err)
				}
				for _, decl := range file.Decls {
					if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
						declared[fn.Name.Name] = true
					}
				}
			}
		}
		for name := range strings.SplitSeq(run[1], "|") {
			checked++
			if !declared[name] {
				t.Errorf("a -race step's -run names %s, which no package the step lists declares, so it races "+
					"nothing: name the test as it is now, and the package it lives in", name)
			}
		}
	}
	if checked < 10 {
		t.Fatalf("checked %d names in the race steps' -run patterns; the workflow parse stopped working", checked)
	}
}

var raceRunPattern = regexp.MustCompile(`-run '\^\(?([A-Za-z0-9_|]+)\)?\$'`)

// Race steps use YAML folded scalars, so packages appear as ordinary words. The ./ is load-bearing:
// a race step's comment may name a package without racing it.
var runPackage = regexp.MustCompile(`\./(?:internal|cmd)/[A-Za-z0-9._/-]+`)

// Splitting on "- name:" approximates steps; over-collecting is safe, as a path must appear in a -race step.
func racedPackages(workflow string) map[string]bool {
	packages := map[string]bool{}
	for block := range strings.SplitSeq(workflow, "- name:") {
		if !strings.Contains(block, "-race") {
			continue
		}
		for _, match := range runPackage.FindAllString(block, -1) {
			packages[match] = true
		}
	}
	return packages
}
