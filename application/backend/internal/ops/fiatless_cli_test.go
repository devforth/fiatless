package ops

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A docker that answers fiatless-cli's inspects and records each call; for exec and run it records what the command
// would read in FAKE_SETTING, as docker resolves -e NAME from its own environment.
const fakeDocker = `#!/bin/sh
printf '%s\n' "$*" >>"$FAKE_DIR/argv"
case $1 in
container)
    case $* in
    *State.Running*) echo "$FAKE_RUNNING" ;;
    *Config.User*) echo fiatless ;;
    *Config.Image*) echo fiatless:test ;;
    esac ;;
*)
    : >"$FAKE_DIR/value"
    while [ $# -gt 1 ]; do
        if [ "$1" = -e ] && [ "${2%%=*}" = "$FAKE_SETTING" ]; then
            case $2 in *=*) printf '%s' "${2#*=}" ;; *) printf '%s' "$(printenv "$2")" ;; esac >"$FAKE_DIR/value"
        fi
        shift
    done ;;
esac
`

type fiatlessCLIRun struct {
	argv, value, output string
	err                 error
}

// Runs fiatless-cli reanchor -network n with only these settings, against the fake docker.
func runFiatlessCLI(t *testing.T, running string, settings ...string) fiatlessCLIRun {
	t.Helper()
	wrapper, err := filepath.Abs(filepath.Join("..", "..", "..", "deploy", "fiatless-cli"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "docker"), []byte(fakeDocker), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(wrapper, "reanchor", "-network", "n")
	cmd.Env = append([]string{"PATH=" + filepath.Join(dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE_DIR=" + dir, "FAKE_RUNNING=" + running, "FIATLESS_CONTAINER=api-1",
		"FIATLESS_ENV_FILE=" + filepath.Join(dir, "api.env")}, settings...)
	out, err := cmd.CombinedOutput()
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	value, _ := os.ReadFile(filepath.Join(dir, "value"))
	return fiatlessCLIRun{argv: string(argv), value: string(value), output: string(out), err: err}
}

// The documented way to keep a provider key off a command line: the URL's setting, or a file on this host its _FILE
// names, reaches the command by name whether the container runs or is stopped.
func TestFiatlessCLIHandsTheCommandItsNodeURLByName(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not on PATH")
	}
	const url = "https://archive.example/v1/not-a-key"
	file := filepath.Join(t.TempDir(), "node-url")
	if err := os.WriteFile(file, []byte(url+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The command each branch runs: in the running container, or in a new one of its image.
	for running, command := range map[string]string{"true": " api-1 fiatless reanchor -network n\n",
		"false": " fiatless:test reanchor -network n\n"} {
		for _, setting := range []string{ArchiveURLSetting, TronTraceURLSetting} {
			for _, given := range []string{setting + "=" + url, setting + "_FILE=" + file} {
				run := runFiatlessCLI(t, running, "FAKE_SETTING="+setting, given)
				switch {
				case run.err != nil || !strings.HasSuffix(run.argv, command):
					t.Errorf("running %s, %s: %v %s; docker ran\n%swant it to end %q", running, given, run.err,
						run.output, run.argv, command)
				case run.value != url:
					t.Errorf("running %s, %s: the command reads %s as %q, want the URL", running, given, setting,
						run.value)
				case strings.Contains(run.argv, url):
					t.Errorf("running %s, %s: a command line shows the URL:\n%s", running, given, run.argv)
				}
			}
		}
	}
	for refusal, settings := range map[string][]string{
		"are both set":     {ArchiveURLSetting + "=" + url, ArchiveURLSetting + "_FILE=" + file},
		"node-url.missing": {ArchiveURLSetting + "_FILE=" + file + ".missing"},
	} {
		run := runFiatlessCLI(t, "true", append(settings, "FAKE_SETTING="+ArchiveURLSetting)...)
		if run.err == nil || !strings.Contains(run.output, refusal) || strings.Contains(run.argv, "\nexec ") {
			t.Errorf("%v: fiatless-cli = %v %s; docker ran\n%swant a refusal naming %q before any exec", settings,
				run.err, run.output, run.argv, refusal)
		}
	}
}
