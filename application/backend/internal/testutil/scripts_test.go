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
	out, recorded, err := startFakeTestServer(t, dir)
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

// Runs start against a fake docker that answers as a running, ready server does, and records every call.
func startFakeTestServer(t *testing.T, dir string) (out, calls []byte, err error) {
	t.Helper()
	writeFiles(t, dir, map[string]string{
		"bin/docker": "#!/bin/sh\necho \"$*\" >> \"$FAKE_DOCKER_CALLS\"\ncase \"$*\" in\n" +
			"*Config.Image*) echo \"$FAKE_IMAGE\" ;;\n*inspect*) echo true ;;\n" +
			"*'SELECT datname FROM pg_database'*) cat \"$FAKE_DATABASES\" ;;\nesac\nexit 0\n",
	})
	record := filepath.Join(dir, "calls.txt")
	cmd := exec.Command("bash", repositoryFile(t, "scripts", "test-postgres.sh"), "start")
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_DOCKER_CALLS="+record, "FAKE_DATABASES="+filepath.Join(dir, "databases.txt"), "FAKE_IMAGE="+PostgresImage)
	out, err = cmd.CombinedOutput()
	calls, readErr := os.ReadFile(record)
	if readErr != nil {
		t.Fatal(readErr)
	}
	return out, calls, err
}
