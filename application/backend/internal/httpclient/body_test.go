package httpclient

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestABodyAtTheLimitIsReadAndOnePastItIsRefusedByName(t *testing.T) {
	body, err := ReadBody(strings.NewReader("12345678"), 8)
	if err != nil || string(body) != "12345678" {
		t.Fatalf("a body at the limit = %q, %v; want it whole", body, err)
	}
	if body, err := ReadBody(strings.NewReader("123456789"), 8); !errors.Is(err, ErrResponseTooLarge) || body != nil {
		t.Fatalf("a body past the limit = %q, %v; want the named refusal and no bytes", body, err)
	}
}

// Counted as they decode: past the limit nothing more is decoded, however many rows the body holds.
func TestRowsPastTheLimitAreRefusedBeforeTheyAreDecoded(t *testing.T) {
	rows, err := DecodeRows[struct{ N int }]([]byte(`[{"N":1},{"N":2}]`), 2)
	if err != nil || len(rows) != 2 || rows[1].N != 2 {
		t.Fatalf("two rows at a limit of two = %v, %v", rows, err)
	}
	if rows, err := DecodeRows[struct{ N int }]([]byte(`[]`), 2); err != nil || len(rows) != 0 {
		t.Fatalf("an empty page = %v, %v", rows, err)
	}
	if _, err := DecodeRows[struct{ N int }]([]byte(`{"N":1}`), 2); err == nil {
		t.Fatal("an object was read as a page of rows")
	}
	empty := []byte("[" + strings.TrimSuffix(strings.Repeat("{},", 4<<20), ",") + "]")
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err = DecodeRows[struct{ A, B, C, D string }](empty, 50)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrTooManyRows) {
		t.Fatalf("four million empty rows at a limit of 50 = %v, want the named refusal", err)
	}
	// Decoded whole, they would allocate 64 bytes each: 256 MiB.
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 8<<20 {
		t.Fatalf("refusing them allocated %d bytes", allocated)
	}
}

// What came instead of an array is named by its kind, never its text: a provider's page may echo the request's URL.
func TestANonArrayIsNamedByItsKindAlone(t *testing.T) {
	for body, kind := range map[string]string{
		`"Cannot POST /jsonrpc/SECRETKEY"`: "a string", `{"SECRETKEY":1}`: "an object", `12345`: "a number",
		`true`: "a boolean", `null`: "null",
	} {
		_, err := DecodeRows[struct{ N int }]([]byte(body), 2)
		if err == nil || !strings.HasSuffix(err.Error(), "want a JSON array, got "+kind) ||
			strings.Contains(err.Error(), "SECRETKEY") {
			t.Errorf("%s read as %v, want %s named alone", body, err, kind)
		}
	}
	if rows, err := DecodeRows[struct{ N int }](nil, 2); err == nil {
		t.Errorf("an empty answer read as %v", rows)
	}
}

// The class: io.LimitReader on a response body cuts a valid answer into malformed JSON, as XRPL history's
// account_tx page was (round 22b), and every client that did it read the cut as a provider outage.
func TestNoResponseBodyIsCutAtALimit(t *testing.T) {
	scanned := 0
	err := filepath.WalkDir("../..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		relative, err := filepath.Rel("../..", path)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if slices.ContainsFunc(testSupport, func(dir string) bool { return strings.HasPrefix(relative, dir) }) {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, source, 0)
		if err != nil {
			return err
		}
		scanned++
		ioName := ""
		for _, spec := range file.Imports {
			if importPath, _ := strconv.Unquote(spec.Path.Value); importPath == "io" {
				ioName = "io"
				if spec.Name != nil {
					ioName = spec.Name.Name
				}
			}
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || ioName == "" || len(call.Args) == 0 {
				return true
			}
			function, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || function.Sel.Name != "LimitReader" {
				return true
			}
			if pkg, ok := function.X.(*ast.Ident); !ok || pkg.Name != ioName {
				return true
			}
			if body, ok := call.Args[0].(*ast.SelectorExpr); ok && body.Sel.Name == "Body" {
				t.Errorf("%s:%d cuts a response body at a limit; read it with httpclient.ReadBody, which refuses "+
					"a longer one by name", relative, fset.Position(call.Pos()).Line)
			}
			return true
		})
		return nil
	})
	if err != nil || scanned < 100 {
		t.Fatalf("scanned %d source files: %v", scanned, err)
	}
}
