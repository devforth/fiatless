package testutil

import (
	"os"
	"strings"
	"testing"
)

// DocsQuery is the SQL of a docs page (a path under the docs site, read from internal/<package>) from its first words
// to the end of its block, so a test runs what an operator is told to run.
func DocsQuery(t testing.TB, page, from string) string {
	t.Helper()
	text, err := os.ReadFile("../../../frontend/docs-site/" + page)
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(text), from)
	query, _, closed := strings.Cut(rest, "```")
	if !found || !closed {
		t.Fatalf("%s has no query that starts with %q", page, from)
	}
	return from + query
}
