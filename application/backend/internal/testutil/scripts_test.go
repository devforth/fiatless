package testutil

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func repositoryFile(t *testing.T, parts ...string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join(append([]string{"..", "..", "..", ".."}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func lookPaths(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
}

// CI's budget job fails on any Budget call it cannot place; the ordinary suite finds that first.
func TestTheBudgetScriptFindsThisTreesBudgetTests(t *testing.T) {
	lookPaths(t, "bash")
	out, err := exec.Command("bash", repositoryFile(t, ".github", "ci", "budget-tests.sh"), "-list").CombinedOutput()
	if err != nil || !regexp.MustCompile(`(?m)^\./internal/\S+ Test\w+$`).Match(out) {
		t.Fatalf("budget-tests.sh -list: %v\n%s", err, out)
	}
}

// A budget test that a build constraint leaves out, or that skips, runs nothing, and go test still exits 0.
func TestTheBudgetScriptPassesOnlyABudgetTestThatRanAndPassed(t *testing.T) {
	lookPaths(t, "bash", "go", "jq")
	script, err := os.ReadFile(repositoryFile(t, ".github", "ci", "budget-tests.sh"))
	if err != nil {
		t.Fatal(err)
	}
	budgetTest := func(pkg, constraint, name, body string) string {
		// Split, so this file's own text holds no call the script's discovery would find.
		return constraint + "package " + pkg + "\n\nimport (\n\t\"testing\"\n\n\t\"budgetfixture/testutil\"\n)\n\n" +
			"func " + name + "(t *testing.T) {\n\ttestutil." + "Budget(t)\n" + body + "}\n"
	}
	for _, c := range []struct {
		name   string
		files  map[string]string
		failed string
	}{
		{name: "a test that ran and passed"},
		{
			name: "a test a build constraint leaves out",
			files: map[string]string{
				"tagged/doc.go":         "package tagged\n",
				"tagged/tagged_test.go": budgetTest("tagged", "//go:build budgetfixture\n\n", "TestLeftOut", ""),
			},
			failed: "./tagged TestLeftOut did not pass",
		},
		{
			name:   "a test that skips",
			files:  map[string]string{"skips/skips_test.go": budgetTest("skips", "", "TestSkips", "\tt.Skip(\"no node\")\n")},
			failed: "./skips TestSkips did not pass",
		},
		{
			name:   "a test that fails",
			files:  map[string]string{"fails/fails_test.go": budgetTest("fails", "", "TestFails", "\tt.Fatal(\"over budget\")\n")},
			failed: "./fails TestFails did not pass",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			files := map[string]string{
				".github/ci/budget-tests.sh":          string(script),
				"application/backend/go.mod":          "module budgetfixture\n\ngo 1.21\n",
				"application/backend/testutil/tu.go":  "package testutil\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc Budget(t testing.TB) {\n\tif os.Getenv(\"FIATLESS_BUDGET_TESTS\") != \"1\" {\n\t\tt.Skip(\"not a budget run\")\n\t}\n}\n",
				"application/backend/ran/ran_test.go": budgetTest("ran", "", "TestRan", ""),
			}
			for name, body := range c.files {
				files["application/backend/"+name] = body
			}
			writeFiles(t, root, files)
			cmd := exec.Command("bash", filepath.Join(root, ".github", "ci", "budget-tests.sh"))
			cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "GOTOOLCHAIN=local")
			out, err := cmd.CombinedOutput()
			if !strings.Contains(string(out), "== ./ran TestRan") || !strings.Contains(string(out), "--- PASS: TestRan") {
				t.Fatalf("the passing test did not run:\n%s", out)
			}
			if c.failed == "" {
				if err != nil {
					t.Fatalf("the script failed a test that passed: %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(string(out), c.failed) {
				t.Fatalf("want the script to fail naming %q, got %v:\n%s", c.failed, err, out)
			}
		})
	}
}

// A killed test binary leaves its databases on the shared server; the next start drops those whose binary is gone.
func TestTheTestServerStartDropsTheDatabasesOfGoneTestBinariesAlone(t *testing.T) {
	lookPaths(t, "bash", "ps")
	dir := t.TempDir()
	const gone = 99999999 // above any kernel's pid_max
	live := os.Getpid()
	databases := []string{
		"fiatless", "postgres", "template1", "teststack", "t_custom",
		fmt.Sprintf("t_server_%d_1_template", gone),
		fmt.Sprintf("t_server_%d_1_17", gone),
		fmt.Sprintf("t_runtime_%d_2_3", gone),
		// A package name ending in digits: pid 2 is the kernel's, so a pid read from the left keeps this one.
		fmt.Sprintf("t_foo_2_%d_1_5", gone),
		fmt.Sprintf("t_app_%d_1_template", live),
		fmt.Sprintf("t_app_%d_1_4", live),
		fmt.Sprintf("t_x_%d_1_4_extra", gone),
	}
	writeFiles(t, dir, map[string]string{"databases.txt": strings.Join(databases, "\n") + "\n"})
	out, recorded, err := startFakeTestServer(t, dir, PostgresImage)
	if err != nil {
		t.Fatalf("start: %v\n%s", err, out)
	}
	var dropped []string
	for _, m := range regexp.MustCompile(`DROP DATABASE IF EXISTS (\S+)`).FindAllStringSubmatch(string(recorded), -1) {
		dropped = append(dropped, m[1])
	}
	want := []string{databases[5], databases[6], databases[7], databases[8]}
	slices.Sort(dropped)
	slices.Sort(want)
	if !slices.Equal(dropped, want) {
		t.Fatalf("dropped %v, want %v\ncalls:\n%s", dropped, want, recorded)
	}
	for _, name := range want {
		if !strings.Contains(string(out), "dropped "+name) {
			t.Errorf("start does not say it dropped %s:\n%s", name, out)
		}
	}
	if strings.Index(string(recorded), "pg_isready") > strings.Index(string(recorded), "SELECT datname") {
		t.Errorf("start listed the databases before the server was ready:\n%s", recorded)
	}
}

// A running server keeps the release it started with, so after the pin moves, start refuses it and touches nothing.
func TestTheTestServerStartRefusesAServerOfAnotherRelease(t *testing.T) {
	lookPaths(t, "bash", "ps")
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"databases.txt": "fiatless\n"})
	const other = "the-previous-release"
	out, recorded, err := startFakeTestServer(t, dir, other)
	if err == nil || !strings.Contains(string(out), other) || !strings.Contains(string(out), PostgresImage) {
		t.Fatalf("start on a server of %s: %v, want a refusal naming both releases:\n%s", other, err, out)
	}
	for _, call := range []string{"rm ", "run ", "pg_database", "DROP"} {
		if strings.Contains(string(recorded), call) {
			t.Errorf("start refused the server and still ran %q:\n%s", call, recorded)
		}
	}
}

// Runs start against a fake docker that answers as a running, ready server of image does, and records every call.
func startFakeTestServer(t *testing.T, dir, image string) (out, calls []byte, err error) {
	t.Helper()
	writeFiles(t, dir, map[string]string{
		"bin/docker": "#!/bin/sh\necho \"$*\" >> \"$FAKE_DOCKER_CALLS\"\ncase \"$*\" in\n" +
			"*Config.Image*) echo \"$FAKE_IMAGE\" ;;\n*inspect*) echo true ;;\n" +
			"*'SELECT datname FROM pg_database'*) cat \"$FAKE_DATABASES\" ;;\nesac\nexit 0\n",
	})
	record := filepath.Join(dir, "calls.txt")
	cmd := exec.Command("bash", repositoryFile(t, "scripts", "test-postgres.sh"), "start")
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_DOCKER_CALLS="+record, "FAKE_DATABASES="+filepath.Join(dir, "databases.txt"), "FAKE_IMAGE="+image)
	out, err = cmd.CombinedOutput()
	calls, readErr := os.ReadFile(record)
	if readErr != nil {
		t.Fatal(readErr)
	}
	return out, calls, err
}
