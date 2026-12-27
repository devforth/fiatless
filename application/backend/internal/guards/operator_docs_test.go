package guards

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	operatorPages    = "../../../frontend/docs-site/operate"
	operatorJSONPath = "../../api/operator.json"
	repositoryRoot   = "../../../.."
)

// gen.mjs writes these from the code, so their names are real by construction.
var generatedOperatorPages = []string{"reference/alerts.md", "reference/cli.md", "reference/http.md", "reference/settings.md"}

// The shipped source a name on an operator page must come from; a name left only in a comment passes.
var shippedSource = []struct{ dir, pattern string }{
	{"application/backend", `\.(go|sql|ya?ml|json)$`},
	{"application/frontend/admin-app", `\.(ts|vue)$`},
	{"application/deploy", ``},
	{"scripts", `\.sh$`},
}

var (
	upperName   = regexp.MustCompile(`^[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+$`)
	snakeName   = regexp.MustCompile(`^[a-z][a-z0-9]*(?:_[a-z0-9]+)+$`)
	dottedName  = regexp.MustCompile(`^[a-z][a-z0-9_]*(?:[.:][a-z0-9_]+)+$`)
	codeSpan    = regexp.MustCompile("`([^`\n]+)`")
	cliCall     = regexp.MustCompile(`(?:^|[\s/])fiatless(?:-cli)?\s+([a-z][a-z0-9-]*)(.*)`)
	envLine     = regexp.MustCompile(`^\s*(?:export\s+)?([A-Z][A-Z0-9_]*)=`)
	assignments = regexp.MustCompile(`(?m)^(?:#\s*)?([A-Z][A-Z0-9_]*)=`)
	sourceToken = regexp.MustCompile(`[A-Za-z0-9_]+(?:[.:][A-Za-z0-9_]+)*`)
	upperInText = regexp.MustCompile(`\b[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+\b`)
)

type operatorNames struct {
	settings map[string]bool
	commands map[string]map[string]bool
	words    map[string]bool
	dotted   map[string]bool
}

func TestOperatorDocsNameRealThings(t *testing.T) {
	names := realOperatorNames(t)
	pages := 0
	err := filepath.WalkDir(operatorPages, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".md") {
			return err
		}
		page, err := filepath.Rel(operatorPages, path)
		if err != nil || slices.Contains(generatedOperatorPages, page) {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		pages++
		for _, problem := range names.check("operate/"+page, string(raw)) {
			t.Error(problem)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The section has dozens of pages; a handful means the walk lost it.
	if pages < 30 {
		t.Fatalf("read %d hand-written operator pages under %s; the docs site moved", pages, operatorPages)
	}
}

// A restore is pasted as one block: after a step that failed, none may delete the only log or the old database, or start
// the restored one with no recovery open.
func TestARestoreStopsAtTheStepThatFails(t *testing.T) {
	page, err := os.ReadFile(operatorPages + "/run/backups-and-recovery.md")
	if err != nil {
		t.Fatal(err)
	}
	guarded := 0
	for _, block := range regexp.MustCompile("(?s)```sh\n(.*?)```").FindAllStringSubmatch(string(page), -1) {
		if !strings.Contains(block[1], "docker rm fiatless") && !strings.Contains(block[1], "docker volume rm") {
			continue
		}
		guarded++
		steps := strings.Split(strings.TrimSpace(strings.ReplaceAll(block[1], "\\\n", " ")), "\n")
		for _, step := range steps[:len(steps)-1] {
			if !strings.HasSuffix(step, "&&") {
				t.Errorf("the restore goes on when this step fails: %s", strings.TrimSpace(step))
			}
		}
	}
	if guarded != 3 {
		t.Fatalf("read %d restore blocks that delete something, want the one image's two and the local stack's", guarded)
	}
}

func TestTheOperatorDocsCheckNamesWhatIsNotReal(t *testing.T) {
	names := operatorNames{
		settings: map[string]bool{"BSC_RPS": true, "ETHEREUM_WALLET_MNEMONIC": true},
		commands: map[string]map[string]bool{"clear-halt": {"-checkpoint": true, "-reason": true}, "help": {}},
		words:    map[string]bool{"chain_sync_checkpoints": true, "withdrawal": true, "failed": true, "audit_events": true},
		dotted:   map[string]bool{"withdrawal.failed": true},
	}
	page := strings.Join([]string{
		"---", "title: Page", "external: [pg_dump, POSTGRES_PASSWORD]", "---",
		"Set `BSC_RPS=25`, keep `ETHEREUM_WALLET_MNEMONIC_FILE`, read `chain_sync_checkpoints` and `withdrawal.failed`.",
		"Run `fiatless clear-halt -checkpoint <uuid> -reason \"why\"` or `pg_dump` with `POSTGRES_PASSWORD`.",
		"Set `BSC_RCP` and `ETHEREUM_RCP_URL`, read `chain_sync_checkpionts` and `withdrawal.faild` and `audit_events.who`.",
		"```sh",
		"docker exec fiatless /app/fiatless clear-halt \\",
		"  -checkpoint <uuid> -operator you",
		"fiatless-cli clear-halts -h",
		"TRONSCAN_RPS=5",
		"```",
	}, "\n")
	want := []string{
		"operate/x.md:7: `BSC_RCP` is not a setting Fiatless reads",
		"operate/x.md:7: `ETHEREUM_RCP_URL` is not a setting Fiatless reads",
		"operate/x.md:7: `chain_sync_checkpionts` is in no shipped source",
		"operate/x.md:7: `withdrawal.faild` is in no shipped source",
		"operate/x.md:7: `audit_events.who` is in no shipped source",
		"operate/x.md:9: fiatless clear-halt has no flag -operator",
		"operate/x.md:11: fiatless clear-halts is no command",
		"operate/x.md:12: `TRONSCAN_RPS` is not a setting Fiatless reads",
	}
	got := names.check("operate/x.md", page)
	for i := range got {
		got[i], _, _ = strings.Cut(got[i], " (")
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the check found\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func realOperatorNames(t *testing.T) operatorNames {
	t.Helper()
	raw, err := os.ReadFile(operatorJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	var reference struct {
		CLI struct {
			Groups []struct {
				Commands []struct {
					Name, Description string
					Flags             []struct{ Flag, Meaning string }
				}
			}
		}
		Settings []struct{ Name string }
	}
	if err := json.Unmarshal(raw, &reference); err != nil {
		t.Fatal(err)
	}
	// main answers help and version before the operator commands.
	names := operatorNames{settings: map[string]bool{}, commands: map[string]map[string]bool{"help": {}, "version": {}},
		words: map[string]bool{}, dotted: map[string]bool{}}
	for _, setting := range reference.Settings {
		names.settings[setting.Name] = true
	}
	for _, group := range reference.CLI.Groups {
		for _, command := range group.Commands {
			flags := map[string]bool{}
			text := command.Description
			for _, flag := range command.Flags {
				for word := range strings.FieldsSeq(flag.Flag) {
					if strings.HasPrefix(word, "-") {
						flags[word] = true
					}
				}
				text += " " + flag.Meaning
			}
			names.commands[command.Name] = flags
			// A command's own fallback setting, such as the archive URL reanchor reads when -archive is left out.
			for _, name := range upperInText.FindAllString(text, -1) {
				names.settings[name] = true
			}
		}
	}
	// The templates also name the console's and compose's settings, and an added EVM network's.
	for _, template := range []string{".env.example", "application/deploy/production/production.env.reference"} {
		text, err := os.ReadFile(filepath.Join(repositoryRoot, template))
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range assignments.FindAllStringSubmatch(string(text), -1) {
			names.settings[match[1]] = true
		}
	}
	for _, source := range shippedSource {
		pattern := regexp.MustCompile(source.pattern)
		err := filepath.WalkDir(filepath.Join(repositoryRoot, source.dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				// .adminforth and .spa are the console's ignored build output: a stale one would keep a deleted name real.
				if slices.Contains([]string{"node_modules", "testdata", "testutil", ".adminforth", ".spa"}, entry.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if !pattern.MatchString(path) || strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, ".test.ts") ||
				strings.HasSuffix(path, ".e2e.ts") {
				return nil
			}
			text, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, token := range sourceToken.FindAllString(string(text), -1) {
				if strings.ContainsAny(token, ".:") {
					names.dotted[token] = true
				}
				for _, word := range strings.FieldsFunc(token, func(r rune) bool { return r == '.' || r == ':' }) {
					names.words[word] = true
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(names.commands) < 10 || len(names.settings) < 50 || len(names.words) < 10000 {
		t.Fatalf("read %d commands, %d settings and %d source words; an input moved", len(names.commands),
			len(names.settings), len(names.words))
	}
	return names
}

// Each problem names the page, the line and the name.
func (n operatorNames) check(page, raw string) []string {
	var problems []string
	report := func(line int, format string, args ...any) {
		problems = append(problems, fmt.Sprintf("%s:%d: %s", page, line, fmt.Sprintf(format, args...)))
	}
	lines := strings.Split(raw, "\n")
	external := map[string]bool{}
	start := 0
	if len(lines) > 0 && lines[0] == "---" {
		end := slices.Index(lines[1:], "---") + 1
		var front struct{ External []string }
		if end == 0 || yaml.Unmarshal([]byte(strings.Join(lines[1:end], "\n")), &front) != nil {
			report(1, "its frontmatter is not YAML closed by ---")
			return problems
		}
		for _, name := range front.External {
			external[name] = true
		}
		start = end + 1
	}
	setting := func(line int, name string) {
		if !upperName.MatchString(name) || external[name] || n.settings[name] || n.settings[strings.TrimSuffix(name, "_FILE")] {
			return
		}
		report(line, "`%s` is not a setting Fiatless reads (add it to external: if it is another program's)", name)
	}
	call := func(line int, text string) {
		for _, match := range cliCall.FindAllStringSubmatch(text, -1) {
			flags, known := n.commands[match[1]]
			if !known {
				report(line, "fiatless %s is no command (fiatless help lists them)", match[1])
				continue
			}
			for word := range strings.FieldsSeq(match[2]) {
				flag, _, _ := strings.Cut(word, "=")
				if !strings.HasPrefix(flag, "-") || flag == "-" || flags[flag] || slices.Contains([]string{"-h", "-help", "--help"}, flag) {
					continue
				}
				report(line, "fiatless %s has no flag %s (its usage lists them)", match[1], flag)
			}
		}
	}
	fenced := false
	for index := start; index < len(lines); index++ {
		number, line := index+1, lines[index]
		if strings.HasPrefix(strings.TrimSpace(line), "```") || strings.HasPrefix(strings.TrimSpace(line), "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			// A command continued with \ is one call.
			for strings.HasSuffix(line, "\\") && index+1 < len(lines) {
				index++
				line = strings.TrimSuffix(line, "\\") + " " + lines[index]
			}
			call(number, line)
			if match := envLine.FindStringSubmatch(line); match != nil {
				setting(number, match[1])
			}
			continue
		}
		for _, span := range codeSpan.FindAllStringSubmatch(line, -1) {
			text := span[1]
			name, _, _ := strings.Cut(text, "=")
			switch {
			case cliCall.MatchString(text):
				call(number, text)
			case upperName.MatchString(name):
				setting(number, name)
			case external[text]:
			case snakeName.MatchString(text) && !n.words[text]:
				report(number, "`%s` is in no shipped source (add it to external: if it is another program's)", text)
			case dottedName.MatchString(text) && !n.dotted[text] && !allIn(n.words, strings.FieldsFunc(text, isDot)):
				report(number, "`%s` is in no shipped source (add it to external: if it is another program's)", text)
			}
		}
	}
	return problems
}

func isDot(r rune) bool { return r == '.' || r == ':' }

func allIn(words map[string]bool, parts []string) bool {
	for _, part := range parts {
		if !words[part] {
			return false
		}
	}
	return true
}
