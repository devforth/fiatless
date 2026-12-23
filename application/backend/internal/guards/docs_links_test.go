package guards

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"
)

var (
	// A docs site link as the code, the console and the deploy files write it, up to its anchor.
	docsSiteLink = regexp.MustCompile(`https://fiatless\.devforth\.io/[A-Za-z0-9_./-]*(?:#[A-Za-z0-9_-]+)?`)
	// The repository docs the site replaced.
	retiredDocsPath = regexp.MustCompile(`docs/(?:runbooks|V1-)`)
	pageAnchorID    = regexp.MustCompile(`\bid="([^"]+)"`)
)

// What an operator is handed (an error, a log line, a console text, a template's comment) opens a section of the
// docs site, never a repository doc file.
func TestEveryDocsLinkOpensASectionOfTheSite(t *testing.T) {
	links := 0
	for _, root := range []string{"application/backend", "application/frontend/admin-app", "application/deploy", "scripts",
		".github", ".env.example", ".releaserc.json"} {
		err := filepath.WalkDir(filepath.Join(repositoryRoot, root), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if name := entry.Name(); name == "node_modules" || name == "dist" || name == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			where, _ := filepath.Rel(repositoryRoot, path)
			for number, line := range strings.Split(string(body), "\n") {
				if retiredDocsPath.MatchString(line) {
					t.Errorf("%s:%d names %q: link its docs site section instead", where, number+1,
						retiredDocsPath.FindString(line))
				}
				for _, link := range docsSiteLink.FindAllString(line, -1) {
					links++
					if problem := docsLinkProblem(strings.TrimRight(link, ".")); problem != "" {
						t.Errorf("%s:%d: %s", where, number+1, problem)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The runtime texts, the alert rules and their tests hold well over a hundred.
	if links < 100 {
		t.Fatalf("found %d docs site links; the walk lost the code", links)
	}
}

// The site's own links and assets start at the base docs.yml builds it for, the root of its host.
func TestTheDocsSiteIsBuiltForTheRootOfItsHost(t *testing.T) {
	body, err := os.ReadFile(filepath.Join(repositoryRoot, ".github/workflows/docs.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "\n          DOCS_BASE: /\n") {
		t.Error("docs.yml builds the docs site for another base than /, so its pages load no styles and its links open nothing")
	}
}

// Why a docs site link opens no page, or no section of it; empty when it opens both.
func docsLinkProblem(link string) string {
	path, anchor, _ := strings.Cut(strings.TrimPrefix(link, "https://fiatless.devforth.io/"), "#")
	if path == "" || strings.HasSuffix(path, "/") {
		path += "index"
	}
	body, err := os.ReadFile(filepath.Join(operatorPages, "..", strings.TrimSuffix(path, ".html")+".md"))
	if err != nil {
		return link + " opens no page of the docs site"
	}
	if anchor == "" {
		return ""
	}
	fenced := false
	for line := range strings.SplitSeq(string(body), "\n") {
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fenced = !fenced
		}
		if !fenced && strings.HasPrefix(line, "#") && headingID(line) == anchor {
			return ""
		}
		for _, id := range pageAnchorID.FindAllStringSubmatch(line, -1) {
			if id[1] == anchor {
				return ""
			}
		}
	}
	return link + " opens a page with no section #" + anchor
}

// A heading's {#id}, or its text slugged as the site slugs it: each run of other characters becomes one hyphen.
func headingID(line string) string {
	text := strings.TrimSpace(strings.TrimLeft(line, "#"))
	if _, id, explicit := strings.Cut(text, " {#"); explicit {
		return strings.TrimSuffix(id, "}")
	}
	var slug strings.Builder
	gap := false
	for _, character := range strings.ToLower(text) {
		if !unicode.IsLetter(character) && !unicode.IsDigit(character) {
			gap = true
			continue
		}
		if gap && slug.Len() > 0 {
			slug.WriteByte('-')
		}
		gap = false
		slug.WriteRune(character)
	}
	return slug.String()
}
