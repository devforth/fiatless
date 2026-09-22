package schemaupgrade

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// A refusal test that asserts only `if err == nil { t.Fatal(...) }` passes on
// any error at all. This repository has the scar: a misspelled column made
// "the INSERT was refused" green, and `bitcoinutxo.Select` returning
// ErrInsufficientFunds instead of its own error is classified as a WAIT by
// bitcoinoutbound/worker.go, so a misconfigured fee policy would park every
// Bitcoin withdrawal forever with no operator signal and no failing test.
//
// WHY THE PIN MUST BIND TO THE SAME IDENTIFIER. "A pin appears nearby" is not
// a pin. A `strings.Contains` on a fixture string, an `errors.Is` on an
// unrelated error, or a `t.Logf("%v", err)` all put the right words in the
// right place while asserting nothing about the error under test. This walks
// the enclosing block and requires the pin to take the very identifier the
// `== nil` test named.
//
// The budget shrinks only. It is seeded at the measured count so the guard
// lands green, and every entry removed from it is a refusal that now names
// what refused.
const refusalBudgetFile = "refusal_budget.txt"

type unpinnedRefusal struct {
	file string
	line int
	name string
}

func TestEveryRefusalAssertionNamesWhatRefused(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test's own file")
	}
	root := filepath.Join(filepath.Dir(thisFile), "..")

	var found []unpinnedRefusal
	walked := 0
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return err
		}
		walked++
		found = append(found, unpinnedRefusalsIn(t, path, root)...)
		return nil
	})
	if err != nil {
		t.Fatalf("walk the test tree: %v", err)
	}
	// The walk is over a path built at runtime; if it stops matching, every
	// assertion below is vacuously satisfied.
	if walked < 300 {
		t.Fatalf("only %d test files were parsed under %s; the walk is broken "+
			"and this guard is asserting nothing", walked, root)
	}

	budget := readRefusalBudget(t, filepath.Join(filepath.Dir(thisFile), refusalBudgetFile))
	var newlyUnpinned []string
	seen := map[string]bool{}
	for _, refusal := range found {
		key := fmt.Sprintf("%s:%s", refusal.file, refusal.name)
		seen[key] = true
		if !budget[key] {
			newlyUnpinned = append(newlyUnpinned,
				fmt.Sprintf("%s:%d in %s", refusal.file, refusal.line, refusal.name))
		}
	}
	sort.Strings(newlyUnpinned)
	for _, refusal := range newlyUnpinned {
		t.Errorf("%s asserts only that an error is non-nil. Name what refused: "+
			"testutil.RequireRefusal(t, err, sqlState, fragment, operation) for a "+
			"database fence, errors.Is for a Go sentinel. A refusal that accepts "+
			"any error passes on a typo.", refusal)
	}

	var stale []string
	for key := range budget {
		if !seen[key] {
			stale = append(stale, key)
		}
	}
	sort.Strings(stale)
	for _, key := range stale {
		t.Errorf("%s is in %s but is no longer an unpinned refusal: remove the line. "+
			"The budget shrinks only, and a stale entry is a licence nobody needs.",
			key, refusalBudgetFile)
	}
}

// unpinnedRefusalsIn reports every `if <err> == nil { ... t.Fatal ... }` in the
// file whose enclosing block contains no assertion taking that same identifier.
func unpinnedRefusalsIn(t *testing.T, path, root string) []unpinnedRefusal {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	relative, err := filepath.Rel(root, path)
	if err != nil {
		relative = path
	}

	var found []unpinnedRefusal
	var enclosing string
	ast.Inspect(file, func(node ast.Node) bool {
		if declaration, ok := node.(*ast.FuncDecl); ok {
			enclosing = declaration.Name.Name
		}
		block, ok := node.(*ast.BlockStmt)
		if !ok {
			return true
		}
		for _, statement := range block.List {
			branch, ok := statement.(*ast.IfStmt)
			if !ok {
				continue
			}
			name, ok := errorIsNilTest(branch)
			if !ok || !failsInside(branch.Body) {
				continue
			}
			if blockPins(block, branch, name) {
				continue
			}
			found = append(found, unpinnedRefusal{
				file: relative,
				line: fset.Position(branch.Pos()).Line,
				name: enclosing,
			})
		}
		return true
	})
	return found
}

// errorIsNilTest matches `<ident> == nil` where the identifier is an error by
// name. A condition with more clauses -- `err == nil || !strings.Contains(...)`
// -- is already pinned and is not matched here.
func errorIsNilTest(branch *ast.IfStmt) (string, bool) {
	comparison, ok := branch.Cond.(*ast.BinaryExpr)
	if !ok || comparison.Op != token.EQL {
		return "", false
	}
	identifier, ok := comparison.X.(*ast.Ident)
	if !ok {
		return "", false
	}
	nilLiteral, ok := comparison.Y.(*ast.Ident)
	if !ok || nilLiteral.Name != "nil" {
		return "", false
	}
	lowered := strings.ToLower(identifier.Name)
	if lowered != "err" && !strings.HasSuffix(lowered, "err") && !strings.HasSuffix(lowered, "error") {
		return "", false
	}
	return identifier.Name, true
}

func failsInside(body *ast.BlockStmt) bool {
	fails := false
	ast.Inspect(body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if strings.HasPrefix(selector.Sel.Name, "Fatal") || strings.HasPrefix(selector.Sel.Name, "Error") {
			fails = true
		}
		return true
	})
	return fails
}

// blockPins reports whether anything else in the same block asserts something
// about `name` -- passes it to a call, reads its .Error(), or compares a field
// of it. The `== nil` branch itself is skipped: it is the thing being judged.
func blockPins(block *ast.BlockStmt, judged *ast.IfStmt, name string) bool {
	pinned := false
	for _, statement := range block.List {
		if statement == ast.Stmt(judged) {
			continue
		}
		ast.Inspect(statement, func(node ast.Node) bool {
			switch typed := node.(type) {
			case *ast.CallExpr:
				for _, argument := range typed.Args {
					if mentions(argument, name) {
						pinned = true
					}
				}
			case *ast.BinaryExpr:
				if mentions(typed.X, name) || mentions(typed.Y, name) {
					pinned = true
				}
			case *ast.UnaryExpr:
				if typed.Op == token.AND && mentions(typed.X, name) {
					pinned = true
				}
			}
			return !pinned
		})
		if pinned {
			return true
		}
	}
	return false
}

func mentions(expression ast.Expr, name string) bool {
	found := false
	ast.Inspect(expression, func(node ast.Node) bool {
		if identifier, ok := node.(*ast.Ident); ok && identifier.Name == name {
			found = true
		}
		return !found
	})
	return found
}

func readRefusalBudget(t *testing.T, path string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", refusalBudgetFile, err)
	}
	budget := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		budget[line] = true
	}
	return budget
}
