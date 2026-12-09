package server

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/app"
)

// A stop drains requests, then waits for running tasks; killed sooner, a task's cut claim waits out its lease. Both
// reference compositions give the api that long before SIGKILL.
func TestTheReferenceComposeLetsTheAPIFinishItsStop(t *testing.T) {
	// gocron's Shutdown waits its stop timeout plus 2 s.
	need := shutdownTimeout + app.SchedulerStopTimeout + 2*time.Second
	for deployment, service := range map[string]string{"production": "api", "local": "fiatless"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", deployment, "compose.yml"))
		if err != nil {
			t.Fatal(err)
		}
		block := regexp.MustCompile(`(?ms)^  ` + service + `:\n(.*?)(?:^  [a-z][a-z0-9-]*:\n|^\S|\z)`).
			FindStringSubmatch(string(raw))
		if block == nil {
			t.Fatalf("the %s composition has no %s service", deployment, service)
		}
		grace := regexp.MustCompile(`(?m)^    stop_grace_period:\s*(\S+)\s*$`).FindStringSubmatch(block[1])
		if grace == nil {
			t.Fatalf("the %s %s service sets no stop_grace_period, so compose kills it after 10 s; it needs %s",
				deployment, service, need)
		}
		if given, err := time.ParseDuration(grace[1]); err != nil || given < need {
			t.Errorf("the %s %s service stops in %s (%v), short of the %s its own stop takes", deployment, service,
				grace[1], err, need)
		}
	}
}
