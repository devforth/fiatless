package ops

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A restart keeps the old environment, so a changed credential never reaches the api.
func TestTheUsageSaysACredentialChangeRecreatesTheAPI(t *testing.T) {
	if usage := strings.Join(strings.Fields(Usage), " "); !strings.Contains(usage,
		"editing that variable and recreating the api with the new environment") {
		t.Fatal("the usage text does not say a credential change needs the api recreated")
	}
}

// The pages an operator reads: the runbooks, and the docs site's operator pages they move to.
func operatorDocs(t *testing.T) []string {
	t.Helper()
	pages, err := filepath.Glob(filepath.Join("..", "..", "..", "..", "docs", "runbooks", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(filepath.Join("..", "..", "..", "frontend", "docs-site", "operate"),
		func(path string, entry fs.DirEntry, err error) error {
			if err == nil && strings.HasSuffix(path, ".md") {
				pages = append(pages, path)
			}
			return err
		}); err != nil {
		t.Fatal(err)
	}
	return pages
}

// A plain up -d keeps a changed NAME_FILE secret and a restart keeps the old environment file, so every recreate step
// an operator reads says --force-recreate; only the deploy and its rollback, which change the images, say api admin.
func TestEveryRecreateStepForcesTheRecreate(t *testing.T) {
	files := operatorDocs(t)
	if len(files) == 0 {
		t.Fatal("no operator page found")
	}
	for _, root := range []string{"..", filepath.Join("..", "..", "cmd")} {
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
				files = append(files, path)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	steps := 0
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		// Unwrapped: a step can break across lines.
		for _, step := range regexp.MustCompile(`up -d (\S+)( \S+)?`).FindAllStringSubmatch(
			strings.Join(strings.Fields(string(raw)), " "), -1) {
			steps++
			if step[1] != "--force-recreate" && (step[1] != "api" || step[2] != " admin") {
				t.Errorf("%s says %q: write up -d --force-recreate api", file, step[0])
			}
		}
	}
	if steps < 20 {
		t.Fatalf("found %d recreate steps; the runbooks or the operator texts moved", steps)
	}
}

// One path per action: a command whose action has a console door is gone, and neither the usage nor an operator's
// page names it.
func TestACommandWithAConsoleDoorIsGone(t *testing.T) {
	pages := operatorDocs(t)
	if len(pages) < 10 {
		t.Fatalf("found %d operator pages", len(pages))
	}
	pages = append(pages, filepath.Join("..", "..", "..", "deploy", "production", "production.env.reference"))
	texts := map[string]string{"the usage": Usage}
	for _, page := range pages {
		raw, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		texts[page] = string(raw)
	}
	for _, command := range []string{
		"clear-halt", "resolve-case", "fail-payout", "release-repeated-payout", "resolve-arrival", "payment-arrivals",
		"resolve-payment-arrivals", "admit-asset", "enable-asset", "enable-asset-deposit", "enable-asset-withdraw",
		"bind-treasury", "set-sweep-policy", "remove-sweep-policy", "hold-payout-sends", "release-payout-sends",
	} {
		// A route path such as .../clear-halt is the console's door, not the command.
		named := regexp.MustCompile(`(^|[^\w/-])` + command + `($|[^\w-])`)
		for source, text := range texts {
			if named.MatchString(text) {
				t.Errorf("%s still names %q", source, command)
			}
		}
		err := Run(context.Background(), nil, Dependencies{}, io.Discard, []string{command})
		if err == nil || !strings.Contains(err.Error(), "unknown command") {
			t.Errorf("%q still runs: %v", command, err)
		}
	}
}

func TestEveryOperatorActionIsReachableFromATerminal(t *testing.T) {
	for _, command := range []string{
		"supersede-reorg-case",
		"settle-payout",
		"fail-spent-payout",
		"settle-spent-payout",
		"approve-xrpl-issuer",
		"history",
		"history-resume",
		"recovery-begin",
		"recovery-status",
		"recovery-match-payout",
		"recovery-record-outflow",
		"recovery-index-floor",
		"recovery-accept",
		"reanchor",
		"evm-untraceable-pass",
		"solana-unreadable-check",
		"reverse-gap-credit",
	} {
		if !strings.Contains(Usage, command) {
			t.Errorf("%q is not in the usage text, so an operator cannot discover it", command)
		}
		// The error text discriminates: an unknown command says "unknown command", a dispatched one fails on its flags.
		var out strings.Builder
		err := Run(context.Background(), nil, Dependencies{}, &out, []string{command})
		if err != nil && strings.Contains(err.Error(), "unknown command") {
			t.Errorf("%q has no dispatch arm: %v", command, err)
		}
	}
}

// Flag names come from each subcommand's -h output; Parse handles -h, so the nil db is never touched.
func TestEveryFlagIsInTheUsageText(t *testing.T) {
	// "history" and "recovery-status" are absent deliberately: they take no flags.
	for _, command := range []string{
		"supersede-reorg-case",
		"settle-payout",
		"fail-spent-payout",
		"settle-spent-payout",
		"approve-xrpl-issuer",
		"history-resume",
		"recovery-begin",
		"recovery-match-payout",
		"recovery-record-outflow",
		"recovery-index-floor",
		"recovery-accept",
		"reanchor",
		"evm-untraceable-pass",
		"solana-unreadable-check",
		"reverse-gap-credit",
	} {
		var out strings.Builder
		_ = Run(context.Background(), nil, Dependencies{}, &out, []string{command, "-h"})

		found := 0
		for _, line := range strings.Split(out.String(), "\n") {
			// PrintDefaults writes "  -name type" for a flag and indents its description with a tab.
			if !strings.HasPrefix(line, "  -") {
				continue
			}
			name := strings.TrimPrefix(strings.TrimSpace(line), "-")
			if cut := strings.IndexByte(name, ' '); cut >= 0 {
				name = name[:cut]
			}
			found++
			// Either terminator (a bool flag ends the line); a bare name would let -project match -project-name.
			if !strings.Contains(Usage, "-"+name+" ") && !strings.Contains(Usage, "-"+name+"\n") {
				t.Errorf("%s -%s is not in the usage text, so an operator cannot discover it", command, name)
			}
		}
		if found == 0 {
			t.Errorf("%s reported no flags; the -h probe stopped working, so this test proved nothing", command)
		}
	}
}
