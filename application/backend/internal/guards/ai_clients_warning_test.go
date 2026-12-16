package guards

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The full-access warning the console's AI clients page shows is the one operate/connect/ai-clients.md shows, word for
// word: an operator who read the docs must not be told less on the page, or the reverse.
func TestTheAIClientsWarningIsTheSameOnThePageAndInTheDocs(t *testing.T) {
	source, err := os.ReadFile(filepath.Join(repositoryRoot, "application", "frontend", "admin-app", "custom", "shared",
		"aiClients.ts"))
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?s)export const FULL_ACCESS_WARNING: readonly string\[\] = \[(.*?)\];`).FindSubmatch(source)
	if block == nil {
		t.Fatal("aiClients.ts holds no FULL_ACCESS_WARNING")
	}
	var lines []string
	for _, quoted := range regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`).FindAllSubmatch(block[1], -1) {
		lines = append(lines, string(quoted[1]))
	}
	if len(lines) < 4 {
		t.Fatalf("the warning has %d lines; the parse lost it", len(lines))
	}
	page, err := os.ReadFile(filepath.Join(operatorPages, "connect", "ai-clients.md"))
	if err != nil {
		t.Fatal(err)
	}
	section := regexp.MustCompile(`(?s)## The full-access warning \{#full-access\}\n(.*?)\n## `).FindSubmatch(page)
	if section == nil {
		t.Fatal("ai-clients.md has no full-access warning section")
	}
	var shown []string
	for _, line := range strings.Split(string(section[1]), "\n") {
		if item, ok := strings.CutPrefix(line, "- "); ok {
			shown = append(shown, item)
		}
	}
	if strings.Join(shown, "\n") != strings.Join(lines, "\n") {
		t.Errorf("the docs' warning differs from the page's:\ndocs:\n%s\npage:\n%s",
			strings.Join(shown, "\n"), strings.Join(lines, "\n"))
	}
}

// The limits the docs state are the ones src/mcp.ts sets.
func TestTheAIClientsLimitsInTheDocsAreTheConsoles(t *testing.T) {
	source, err := os.ReadFile(filepath.Join(repositoryRoot, "application", "frontend", "admin-app", "src", "mcp.ts"))
	if err != nil {
		t.Fatal(err)
	}
	limits := regexp.MustCompile(`pageSize: \{ default: (\d+), max: (\d+) \},[\s\S]*?toolCallsPerRequest: (\d+),[\s\S]*?` +
		`toolTimeoutMs: (\d+)_000,[\s\S]*?callsPerMinute: (\d+),`).FindStringSubmatch(string(source))
	if limits == nil {
		t.Fatal("src/mcp.ts holds no MCP_LIMITS this test can read")
	}
	page, err := os.ReadFile(filepath.Join(operatorPages, "connect", "ai-clients.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []string{
		"| Rows a read returns | " + limits[1] + " unless the client asks for more, " + limits[2] + " at most |",
		"| Calls a client is told to make for one request before it asks you to go on | " + limits[3] + " |",
		"| One call's time | " + limits[4] + " seconds;",
		"| Calls one connection may make in a minute | " + limits[5] + ";",
	} {
		if !strings.Contains(string(page), row) {
			t.Errorf("ai-clients.md's limits table lacks %q, the value src/mcp.ts sets", row)
		}
	}
}
