package ops

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A docker that answers fiatless-cli's inspects as the one image (or, with FAKE_PATH and FAKE_PROJECT, the production
// composition's api, made by compose from the files its labels name) and records each call; for exec, run and compose
// it records what the command would read in FAKE_SETTING, as docker resolves -e NAME from its own environment, and the
// COMPOSE_ variables compose would read.
const fakeDocker = `#!/bin/sh
printf '%s\n' "$*" >>"$FAKE_DIR/argv"
case $1 in
container)
    case $* in
    *State.Running*) echo "$FAKE_RUNNING" ;;
    *.Path*) echo "${FAKE_PATH:-/sbin/tini}" ;;
    *'compose.project"'*) echo "${FAKE_PROJECT:-}" ;;
    *compose.project.config_files*) echo /srv/fiatless/compose.yml,/srv/fiatless/override.yml ;;
    *compose.project.environment_file*) echo /srv/fiatless/operator.env ;;
    *compose.project.working_dir*) echo /srv/fiatless ;;
    *compose.service*) echo api ;;
    *Config.User*) echo fiatless ;;
    *Config.Image*) echo fiatless:test ;;
    esac ;;
*)
    env | grep '^COMPOSE_' | sort >"$FAKE_DIR/compose"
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
	argv, value, compose, output string
	err                          error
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
	compose, _ := os.ReadFile(filepath.Join(dir, "compose"))
	return fiatlessCLIRun{argv: string(argv), value: string(value), compose: string(compose), output: string(out),
		err: err}
}

// The documented way to keep a provider key off a command line: the URL's setting, or a file on this host its _FILE
// names, reaches the command by name whether the container runs or is stopped, in the one image and in the production
// composition. There a running api's command is /app/fiatless itself, never the image's script, and a stopped one's
// runs as compose runs the api, from the files the deploy named, never with docker run, which reads a settings file
// otherwise than compose and gives the command no network, probe or isolation of the api's.
func TestFiatlessCLIHandsTheCommandItsNodeURLByName(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh is not on PATH")
	}
	const url = "https://archive.example/v1/not-a-key"
	file := filepath.Join(t.TempDir(), "node-url")
	if err := os.WriteFile(file, []byte(url+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const deployed = "COMPOSE_ENV_FILES=/srv/fiatless/operator.env\n" +
		"COMPOSE_FILE=/srv/fiatless/compose.yml,/srv/fiatless/override.yml\nCOMPOSE_PATH_SEPARATOR=,\n" +
		"COMPOSE_PROJECT_NAME=fiatless\n"
	// The command each branch runs: in the running container, or in a new one of its image.
	for _, shape := range []struct {
		name, running, command, compose string
		settings                        []string
	}{
		{"the one image, running", "true", " api-1 fiatless reanchor -network n\n", "", nil},
		{"the one image, stopped", "false", " --user fiatless fiatless:test reanchor -network n\n", "", nil},
		{"the composition, running", "true", " api-1 /app/fiatless reanchor -network n\n", "",
			[]string{"FAKE_PATH=/app/fiatless", "FAKE_PROJECT=fiatless"}},
		{"the composition, stopped", "false", " api reanchor -network n\n", deployed,
			[]string{"FAKE_PATH=/app/fiatless", "FAKE_PROJECT=fiatless"}},
	} {
		for _, setting := range []string{ArchiveURLSetting, TronTraceURLSetting} {
			for _, given := range []string{setting + "=" + url, setting + "_FILE=" + file} {
				run := runFiatlessCLI(t, shape.running, append([]string{"FAKE_SETTING=" + setting, given},
					shape.settings...)...)
				last := run.argv[strings.LastIndex(strings.TrimSuffix(run.argv, "\n"), "\n")+1:]
				switch {
				case run.err != nil || !strings.HasSuffix(run.argv, shape.command):
					t.Errorf("%s, %s: %v %s; docker ran\n%swant it to end %q", shape.name, given, run.err, run.output,
						run.argv, shape.command)
				case shape.compose != "" && (run.compose != shape.compose ||
					!strings.HasPrefix(last, "compose --project-directory /srv/fiatless run --rm --no-deps -e ")):
					t.Errorf("%s, %s: docker ran %q with\n%swant compose run --rm --no-deps from the deploy's files:\n%s",
						shape.name, given, last, run.compose, shape.compose)
				case run.value != url:
					t.Errorf("%s, %s: the command reads %s as %q, want the URL", shape.name, given, setting, run.value)
				case strings.Contains(run.argv, url):
					t.Errorf("%s, %s: a command line shows the URL:\n%s", shape.name, given, run.argv)
				}
			}
		}
	}
	empty, newline := filepath.Join(t.TempDir(), "empty"), filepath.Join(t.TempDir(), "newline")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newline, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for refusal, settings := range map[string][]string{
		"are both set":     {ArchiveURLSetting + "=" + url, ArchiveURLSetting + "_FILE=" + file},
		"node-url.missing": {ArchiveURLSetting + "_FILE=" + file + ".missing"},
		// As the api's own _FILE settings: an empty file is refused, never passed on as no value.
		ArchiveURLSetting + "_FILE names an empty file: write " + ArchiveURLSetting + "'s value into it": {
			ArchiveURLSetting + "_FILE=" + empty},
		TronTraceURLSetting + "_FILE names an empty file: write " + TronTraceURLSetting + "'s value into it": {
			TronTraceURLSetting + "_FILE=" + newline},
	} {
		run := runFiatlessCLI(t, "true", append(settings, "FAKE_SETTING="+ArchiveURLSetting)...)
		if run.err == nil || !strings.Contains(run.output, refusal) || strings.Contains(run.argv, "\nexec ") {
			t.Errorf("%v: fiatless-cli = %v %s; docker ran\n%swant a refusal naming %q before any exec", settings,
				run.err, run.output, run.argv, refusal)
		}
	}
}
