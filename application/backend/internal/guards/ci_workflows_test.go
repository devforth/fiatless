package guards

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type workflowStep struct {
	Name             string            `yaml:"name"`
	Uses             string            `yaml:"uses"`
	Run              string            `yaml:"run"`
	With             map[string]string `yaml:"with"`
	Env              map[string]string `yaml:"env"`
	WorkingDirectory string            `yaml:"working-directory"`
	ContinueOnError  any               `yaml:"continue-on-error"`
}

type workflowJob struct {
	Name     string `yaml:"name"`
	Uses     string `yaml:"uses"`
	Strategy struct {
		Matrix struct {
			Shard []int `yaml:"shard"`
		} `yaml:"matrix"`
	} `yaml:"strategy"`
	Defaults struct {
		Run struct {
			WorkingDirectory string `yaml:"working-directory"`
		} `yaml:"run"`
	} `yaml:"defaults"`
	ContinueOnError any            `yaml:"continue-on-error"`
	Steps           []workflowStep `yaml:"steps"`
}

type workflow struct {
	On   map[string]yaml.Node   `yaml:"on"`
	Jobs map[string]workflowJob `yaml:"jobs"`
}

func readWorkflow(t *testing.T, name string) workflow {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(repositoryRoot, ".github", "workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	var parsed workflow
	if err := yaml.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return parsed
}

// A step's job, name and directory, what it runs with its env (the scanner image is there), and whether it can fail
// its job.
type ranStep struct {
	job, name, dir, text string
	gates                bool
}

func ranSteps(w workflow) []ranStep {
	set := func(continueOnError any) bool { return continueOnError != nil && continueOnError != false }
	var steps []ranStep
	for _, id := range slices.Sorted(maps.Keys(w.Jobs)) {
		job := w.Jobs[id]
		for _, step := range job.Steps {
			dir := step.WorkingDirectory
			if dir == "" {
				dir = job.Defaults.Run.WorkingDirectory
			}
			text := step.Run
			for _, value := range step.Env {
				text += "\n" + value
			}
			steps = append(steps, ranStep{id, step.Name, dir, text, !set(step.ContinueOnError) && !set(job.ContinueOnError)})
		}
	}
	return steps
}

// The checks an advisory database decides, each by its directory and its command as ci.yml ran it before.
var advisoryChecks = []struct {
	name, dir string
	command   *regexp.Regexp
}{
	{"the console's npm audit", "application/frontend/admin-app", regexp.MustCompile(`npm audit --omit=dev --audit-level=high`)},
	{"the docs site's npm audit", "application/frontend/docs-site", regexp.MustCompile(`npm audit --omit=dev --audit-level=high`)},
	{"the audit of the SPA trees the image ships", "",
		regexp.MustCompile(`(?s)/code/\.spa/\$spa/package-lock\.json.*npm audit --omit=dev --omit=optional --audit-level=high`)},
	{"Trivy's CRITICAL gate on the image", "",
		regexp.MustCompile(`(?s)image --scanners vuln --severity CRITICAL --exit-code 1 .*ghcr\.io/aquasecurity/trivy:`)},
	{"govulncheck", "application/backend",
		regexp.MustCompile(`go run "golang\.org/x/vuln/cmd/govulncheck@\$\{GOVULNCHECK_VERSION\}" \./\.\.\.`)},
}

// Any of them however spelled; a Trivy run fails its step unless its exit code is 0.
var advisoryGate = regexp.MustCompile(`(?s)\bnpm audit\b|govulncheck|trivy.*--exit-code[= ]+[1-9]|--exit-code[= ]+[1-9].*trivy`)

// A new advisory fails no commit that changed nothing: the advisory checks run in security.yml, never in push CI.
func TestTheAdvisoryChecksRunInTheSecurityWorkflowAlone(t *testing.T) {
	security := readWorkflow(t, "security.yml")
	ran := ranSteps(security)
	for _, check := range advisoryChecks {
		if !slices.ContainsFunc(ran, func(step ranStep) bool {
			return step.gates && step.dir == check.dir && check.command.MatchString(step.text)
		}) {
			t.Errorf("security.yml does not run %s as a step whose failure fails its job", check.name)
		}
	}
	ci := readWorkflow(t, "ci.yml")
	for _, step := range ranSteps(ci) {
		if step.gates && advisoryGate.MatchString(step.text) {
			t.Errorf("ci.yml job %s, step %q fails on an advisory database: it belongs in security.yml", step.job, step.name)
		}
	}
	for id, job := range ci.Jobs {
		if strings.Contains(job.Uses, "security.yml") {
			t.Errorf("ci.yml job %s calls security.yml, so every advisory check gates push CI again", id)
		}
	}

	for _, trigger := range []string{"schedule", "workflow_dispatch", "workflow_call", "push"} {
		if _, ok := security.On[trigger]; !ok {
			t.Errorf("security.yml has no %s trigger", trigger)
		}
	}
	var push struct{ Branches, Paths []string }
	if node, ok := security.On["push"]; ok {
		if err := node.Decode(&push); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(push.Branches, []string{"main"}) {
		t.Errorf("security.yml runs on a push to %v, want main", push.Branches)
	}
	for _, dependencies := range []string{"**/package-lock.json", "**/go.mod", "**/go.sum", "**/Dockerfile*"} {
		if !slices.Contains(push.Paths, dependencies) {
			t.Errorf("a push to main that changes %s does not run security.yml", dependencies)
		}
	}

	review := readWorkflow(t, "dependency-review.yml")
	if _, ok := review.On["pull_request"]; !ok || len(review.On) != 1 {
		t.Errorf("dependency-review.yml runs on %d triggers, want pull_request alone", len(review.On))
	}
	reviews := 0
	for _, job := range review.Jobs {
		for _, step := range job.Steps {
			if strings.HasPrefix(step.Uses, "actions/dependency-review-action@") && step.With["fail-on-severity"] == "high" &&
				step.ContinueOnError == nil && job.ContinueOnError == nil {
				reviews++
			}
		}
	}
	if reviews != 1 {
		t.Errorf("dependency-review.yml holds %d dependency reviews that fail on a high advisory, want 1", reviews)
	}
}

// CI names its backend shards 1 to N; test-shard.sh counts them from 0, so each job runs its shard minus one.
func TestEveryBackendShardRunsUnderItsOwnName(t *testing.T) {
	ci := readWorkflow(t, "ci.yml")
	backend := ci.Jobs["backend"]
	shards, n := backend.Strategy.Matrix.Shard, len(backend.Strategy.Matrix.Shard)
	if n < 2 {
		t.Fatalf("the backend matrix holds shards %v: the parse stopped seeing it", shards)
	}
	for i, shard := range shards {
		if shard != i+1 {
			t.Fatalf("the backend matrix holds shards %v, want 1 to %d", shards, n)
		}
	}
	if want := fmt.Sprintf("(shard ${{ matrix.shard }} of %d)", n); !strings.Contains(backend.Name, want) {
		t.Errorf("the backend job is named %q, want it to say %s", backend.Name, want)
	}
	runs := func(job workflowJob, command string) bool {
		pattern := regexp.MustCompile(regexp.QuoteMeta(command) + `(\s|$)`)
		return slices.ContainsFunc(job.Steps, func(step workflowStep) bool { return pattern.MatchString(step.Run) })
	}
	if want := fmt.Sprintf(`test-shard.sh "$(( ${{ matrix.shard }} - 1 ))" %d)`, n); !runs(backend, want) {
		t.Errorf("no backend step runs %s", want)
	}
	if want := fmt.Sprintf("test-shard.sh --check %d", n); !runs(ci.Jobs["backend-build"], want) {
		t.Errorf("the build does not run %s", want)
	}
}

// The linter and promtool run from their images, by digest and with no network, and gate their jobs.
func TestCIRunsItsToolImagesPinnedAndOffline(t *testing.T) {
	steps := ranSteps(readWorkflow(t, "ci.yml"))
	for _, tool := range []struct {
		job, image string
		commands   []string
	}{
		{"backend-lint", "golangci/golangci-lint", []string{"golangci-lint run ./..."}},
		{"release-contract", "prom/prometheus", []string{"promtool check rules application/deploy/alert-rules.yml",
			"promtool test rules application/deploy/alert-rules.test.yml"}},
	} {
		pinned := regexp.MustCompile(regexp.QuoteMeta(tool.image) + `:[^@'"\s]+@sha256:[0-9a-f]{64}`)
		if !slices.ContainsFunc(steps, func(step ranStep) bool {
			runs := step.job == tool.job && step.gates && pinned.MatchString(step.text) &&
				strings.Contains(step.text, "docker run --rm --network none ")
			for _, command := range tool.commands {
				runs = runs && strings.Contains(step.text, command)
			}
			return runs
		}) {
			t.Errorf("ci.yml's %s job has no gating step that runs %q from %s by digest with --network none",
				tool.job, tool.commands, tool.image)
		}
	}
}
