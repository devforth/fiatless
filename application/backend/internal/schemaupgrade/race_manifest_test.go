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

// `go test` without -race reports nothing about a data race; it reports what the
// test asserts. So a package whose tests spawn goroutines and which no -race
// step runs is simply unchecked for races, however many concurrency tests it
// has -- and nothing about it looks unchecked.
//
// Eight packages were in exactly that state on 2026-09-22, holding sixteen
// goroutine-spawning test functions between them: app/chains, chainsync/scan,
// walletallocation, wallets/core, chainsync/bitcoin, historybackfill, rates and
// routes/blockchains. They were never listed because the race jobs were built
// around the money paths, which is a reasonable place to start and a bad place
// to stop. All eight pass; the omission cost 93 seconds of CI, not a rewrite.
//
// LIMIT, stated rather than implied: this checks the PACKAGE is listed. The
// repository serialization step lists ./internal/repositories behind a -run
// filter naming six tests, and this guard accepts that as covered even though
// other goroutine tests in that package are outside the filter. Tightening it
// means deciding which of those belong in CI, which is a judgement, not a scan.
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
	// A walk that found nothing reads exactly like a repository with no
	// concurrency, and this test would pass loudest at its least useful.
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

// goPackage matches a package path as the workflow writes it. The steps use
// YAML folded scalars, so a step's packages arrive as ordinary words.
var goPackage = regexp.MustCompile(`\./internal/[A-Za-z0-9._/-]+`)

// racedPackages collects every ./internal/... path that appears in a `run:`
// block containing -race. Blocks are separated by the next key at step level,
// which is what the blank-line-and-dash split approximates; over-collecting is
// the safe direction here, since a package wrongly believed raced would have to
// appear literally in a -race step's text.
func racedPackages(workflow string) map[string]bool {
	packages := map[string]bool{}
	for _, block := range strings.Split(workflow, "- name:") {
		if !strings.Contains(block, "-race") {
			continue
		}
		for _, match := range goPackage.FindAllString(block, -1) {
			// A comment in the step explaining an ABSENCE must not be read as a
			// presence: internal/withdrawalreaper is named in one such comment.
			packages[match] = true
		}
	}
	return packages
}
