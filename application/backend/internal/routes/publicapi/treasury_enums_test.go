package publicapi

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
)

// Every reason a position is not settled for, the overview's and a refused Count's, is the spec's one enum.
func TestTheNotSettledReasonsAreTheSpecsEnum(t *testing.T) {
	reasons := []string{treasurycustody.GapNotRead}
	files, _ := filepath.Glob(filepath.Join("..", "..", "treasurycustody", "*.go"))
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			block, ok := decl.(*ast.GenDecl)
			if !ok || block.Tok != token.CONST {
				continue
			}
			for _, spec := range block.Specs {
				constant := spec.(*ast.ValueSpec)
				for index, ident := range constant.Names {
					literal, ok := constant.Values[index].(*ast.BasicLit)
					if ok && strings.HasPrefix(ident.Name, "Reason") && literal.Kind == token.STRING {
						value, _ := strconv.Unquote(literal.Value)
						reasons = append(reasons, value)
					}
				}
			}
		}
	}
	if len(reasons) < 10 {
		t.Fatalf("read %d reasons from treasurycustody, want its ten at least: %v", len(reasons), reasons)
	}
	checker := &openAPIChecker{doc: loadSpecFile(t, operatorSpecPath)}
	enum := checker.shape(map[string]any{"$ref": "#/components/schemas/NotSettledReason"}).enum
	if got, want := slices.Sorted(slices.Values(enum)), slices.Sorted(slices.Values(reasons)); !slices.Equal(got, want) {
		t.Fatalf("NotSettledReason lists %v, treasurycustody's reasons are %v", got, want)
	}
}

// funding.reason is the view's CASE, read from the catalog: a reason the view gains without the spec fails here.
func TestTheFundingReasonsAreTheSpecsEnum(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	var definition string
	if err := db.Raw(`SELECT pg_get_viewdef('public.treasury_funding_status'::regclass, true)`).
		Row().Scan(&definition); err != nil {
		t.Fatal(err)
	}
	var reasons []string
	for _, match := range regexp.MustCompile(`(?:THEN|ELSE) '([a-z_]+)'::text`).FindAllStringSubmatch(definition, -1) {
		reasons = append(reasons, match[1])
	}
	if len(reasons) == 0 {
		t.Fatalf("the view names no reason; the pattern no longer reads it:\n%s", definition)
	}
	funding := loadSpecFile(t, operatorSpecPath).Root["components"].(map[string]any)["schemas"].(map[string]any)["TreasuryFunding"]
	branches := funding.(map[string]any)["properties"].(map[string]any)["reason"].(map[string]any)["oneOf"].([]any)
	var enum []string
	for _, value := range branches[0].(map[string]any)["enum"].([]any) {
		enum = append(enum, value.(string))
	}
	if got, want := slices.Sorted(slices.Values(enum)), slices.Sorted(slices.Values(reasons)); !slices.Equal(got, want) {
		t.Fatalf("TreasuryFunding.reason lists %v, treasury_funding_status says %v", got, want)
	}
}
