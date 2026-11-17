package scan

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"regexp"
	"strings"
	"testing"
)

// D6 (nile2, 2026-11-17): Solana's, Tron's and XRPL's live scanners reported "persist EVM scanner failure". Every
// family's scanner runs this package, so no text of it names one family.
func TestTheSharedScannerNamesNoFamilyInItsTexts(t *testing.T) {
	family := regexp.MustCompile(`\b(EVM|Ethereum|Tron|TRON|Solana|Bitcoin|XRPL)\b`)
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), entry.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		read++
		ast.Inspect(file, func(node ast.Node) bool {
			if literal, ok := node.(*ast.BasicLit); ok && literal.Kind == token.STRING &&
				family.MatchString(literal.Value) {
				t.Errorf("%s: %s names one family", entry.Name(), literal.Value)
			}
			return true
		})
	}
	if read < 4 {
		t.Fatalf("read %d files of the package; the walk stopped seeing it", read)
	}
}
