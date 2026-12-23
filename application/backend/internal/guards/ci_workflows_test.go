package guards

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// release.yml's jobs as plain values, every alias expanded, and the rest of the workflow beside them.
func releaseWorkflow(t *testing.T) (jobs map[string]map[string]any, rest map[string]any) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(repositoryRoot, ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(body, &rest); err != nil {
		t.Fatalf("parse release.yml: %v", err)
	}
	listed, _ := rest["jobs"].(map[string]any)
	delete(rest, "jobs")
	jobs = map[string]map[string]any{}
	for id, job := range listed {
		jobs[id], _ = job.(map[string]any)
	}
	if len(jobs) < 5 {
		t.Fatalf("release.yml holds %d jobs: the parse stopped seeing them", len(jobs))
	}
	return jobs, rest
}

// Every string a value holds, keys and all.
func textOf(t *testing.T, value any) string {
	t.Helper()
	text, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// Docker Hub's secrets live in the release environment, which admits main alone. A job that reads one declares it, and
// none runs semantic-release, whose npm packages could read every secret their job holds.
func TestReleaseJobsReadDockerHubSecretsOnlyInTheReleaseEnvironment(t *testing.T) {
	jobs, rest := releaseWorkflow(t)
	if strings.Contains(textOf(t, rest), "secrets.DOCKERHUB_") {
		t.Error("release.yml reads a Docker Hub secret outside its jobs, so every job holds it")
	}
	readers := 0
	for _, id := range slices.Sorted(maps.Keys(jobs)) {
		job := jobs[id]
		text := textOf(t, job)
		if !strings.Contains(text, "secrets.DOCKERHUB_") {
			continue
		}
		readers++
		environment, _ := job["environment"].(string)
		if named, ok := job["environment"].(map[string]any); ok {
			environment, _ = named["name"].(string)
		}
		if environment != "release" {
			t.Errorf("release.yml job %s reads a Docker Hub secret in environment %q, want release", id, environment)
		}
		if strings.Contains(text, "semantic-release") {
			t.Errorf("release.yml job %s runs semantic-release beside Docker Hub's secrets", id)
		}
	}
	// The secrets check, the platforms' pushes and the publish.
	if readers < 3 {
		t.Fatalf("found %d release.yml jobs that read Docker Hub's secrets: the parse lost them", readers)
	}
}
