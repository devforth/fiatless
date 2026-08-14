package repositories_test

import (
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// ciWorkflowPath and specPath locate the two files whose repository
// serialization regex must stay byte-identical, relative to this package
// directory -- see schema_column_audit_test.go for the established pattern of
// reading repository files by relative path instead of an absolute one.
const (
	ciWorkflowPath = "../../../../.github/workflows/ci.yml"
	specPath       = "../../../../docs/V1-DEFINITION-OF-DONE.md"
)

// runRegexPattern captures the quoted argument of a `go test ... -run '...'`
// invocation.
var runRegexPattern = regexp.MustCompile(`-run '([^']+)'`)

// resolvedTestNameLine matches a `go test -list` output line that is nothing
// but a resolved test name. TestMain in this package logs a great deal of
// migration SQL to stdout before -list's own output, at both INFO and its own
// unadorned lines; anchoring on the full line keeps that noise out.
var resolvedTestNameLine = regexp.MustCompile(`^Test\w+$`)

// extractSerializationRegex reads path and returns the single `-run '...'`
// argument it contains. More or less than one occurrence means the file no
// longer has the shape this guard assumes, which is its own failure -- not
// one of the two reasons TestEverySerializationBoundaryNameResolves exists to
// catch -- so it is fatal rather than accumulated.
func extractSerializationRegex(t *testing.T, path string) string {
	t.Helper()
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	matches := runRegexPattern.FindAllStringSubmatch(string(source), -1)
	if len(matches) != 1 {
		t.Fatalf("%s: expected exactly one `-run '...'` occurrence, found %d", path, len(matches))
	}
	return matches[0][1]
}

// alternativesOf splits a `^(Name1|Name2|...)$`-shaped regex into its bare
// test-name alternatives.
func alternativesOf(t *testing.T, path, pattern string) []string {
	t.Helper()
	inner := strings.TrimSuffix(strings.TrimPrefix(pattern, "^("), ")$")
	if inner == pattern || inner == "" {
		t.Fatalf("%s: -run pattern %q is not the expected ^(Name1|Name2|...)$ shape", path, pattern)
	}
	return strings.Split(inner, "|")
}

// resolvedTestNames shells out to `go test -list` with pattern against this
// package and returns every test name the runner reports as matching.
//
// This is the only way to learn whether a declared alternative resolves.
// go test -run silently ignores alternatives that match no test and still
// exits 0 -- that is exactly how TestCanonicalityGenerationDownSerializes-
// ConcurrentTransition stayed in this regex after its test was deleted, with
// CI green the whole time. Checking the runner's exit code, here or in CI,
// proves nothing; this asks -list what actually resolved and reads the names
// back independently of any exit status.
func resolvedTestNames(t *testing.T, pattern string) map[string]bool {
	t.Helper()
	output, err := exec.Command("go", "test", "-list", pattern, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go test -list %q: %v\n%s", pattern, err, output)
	}
	resolved := map[string]bool{}
	for _, line := range strings.Split(string(output), "\n") {
		if line = strings.TrimSpace(line); resolvedTestNameLine.MatchString(line) {
			resolved[line] = true
		}
	}
	return resolved
}

// TestEverySerializationBoundaryNameResolves is the durable guard against the
// race job's `-run` regex quietly diverging from reality. It independently
// establishes, outside go test -run's own exit code, that (1) the spec and
// CI declare the identical regex -- the spec requires this -- and (2) every
// alternative each file declares resolves to a real test in this package.
func TestEverySerializationBoundaryNameResolves(t *testing.T) {
	ciPattern := extractSerializationRegex(t, ciWorkflowPath)
	specPattern := extractSerializationRegex(t, specPath)

	if ciPattern != specPattern {
		t.Errorf("the serialization regex has diverged between the two files that "+
			"must stay byte-identical:\n  %s: %s\n  %s: %s",
			ciWorkflowPath, ciPattern, specPath, specPattern)
	}

	resolvedCache := map[string]map[string]bool{}
	resolve := func(pattern string) map[string]bool {
		if cached, ok := resolvedCache[pattern]; ok {
			return cached
		}
		names := resolvedTestNames(t, pattern)
		resolvedCache[pattern] = names
		return names
	}

	for _, file := range []struct{ path, pattern string }{
		{ciWorkflowPath, ciPattern},
		{specPath, specPattern},
	} {
		var unresolved []string
		for _, name := range alternativesOf(t, file.path, file.pattern) {
			if !resolve(file.pattern)[name] {
				unresolved = append(unresolved, name)
			}
		}
		if len(unresolved) > 0 {
			sort.Strings(unresolved)
			t.Errorf("%s declares serialization boundary name(s) that resolve to no "+
				"test in ./internal/repositories (go test -run silently ignores these "+
				"instead of failing):\n  %s", file.path, strings.Join(unresolved, "\n  "))
		}
	}
}
