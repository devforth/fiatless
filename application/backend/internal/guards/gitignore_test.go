package guards

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
)

// A relative --env-file: the file a quick start has the reader write, seeds in it, in the checkout they built from.
var envFileArgument = regexp.MustCompile(`--env-file[\s=]+([^\s/$<"'\x60][^\s"'\x60)]*)`)

func TestGitIgnoresEverySeedFileTheDocsWrite(t *testing.T) {
	// Each pair is the doc and the file it has the reader fill with seeds.
	seedFiles := [][2]string{
		{".env.example", ".env"},
		{"application/frontend/docs-site/operate/install/testnet.md", "application/deploy/local/.env"},
	}
	for _, page := range []string{"README.md", "application/frontend/docs-site/operate/index.md"} {
		body, err := os.ReadFile(filepath.Join(repositoryRoot, page))
		if err != nil {
			t.Fatal(err)
		}
		found := envFileArgument.FindAllStringSubmatch(string(body), -1)
		if len(found) == 0 {
			t.Fatalf("%s passes no relative --env-file, so its quick start's file goes unchecked", page)
		}
		for _, match := range found {
			seedFiles = append(seedFiles, [2]string{page, match[1]})
		}
	}
	for _, seed := range seedFiles {
		err := exec.Command("git", "-C", repositoryRoot, "check-ignore", "-q", seed[1]).Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			t.Errorf("%s has the reader write %s, which git add would stage: cover it in .gitignore", seed[0], seed[1])
		} else if err != nil {
			t.Fatalf("git check-ignore %s, which needs git and a checkout: %v", seed[1], err)
		}
	}
}

// Any env file a developer writes stays out of git; the templates beside them stay in.
func TestGitIgnoresEnvFilesButNotTheirTemplates(t *testing.T) {
	for path, ignored := range map[string]bool{
		".env.local":                          true,
		".env.mainnet":                        true,
		"application/deploy/local/.env.local": true,
		".env.example":                        false,
		"application/frontend/admin-app/.env.local.example": false,
	} {
		err := exec.Command("git", "-C", repositoryRoot, "check-ignore", "--no-index", "-q", path).Run()
		var exit *exec.ExitError
		switch {
		case err == nil && !ignored:
			t.Errorf(".gitignore covers the template %s, so a new one would never be committed", path)
		case errors.As(err, &exit) && exit.ExitCode() == 1 && ignored:
			t.Errorf("%s holds seeds and keys, and git add would stage it: cover it in .gitignore", path)
		case err != nil && !errors.As(err, &exit):
			t.Fatalf("git check-ignore %s, which needs git and a checkout: %v", path, err)
		}
	}
}
