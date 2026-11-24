package tasks

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
)

func TestOptionalTasksKeepHealthWithoutGatingReadiness(t *testing.T) {
	scheduler, err := gocron.NewScheduler()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scheduler.Shutdown() })
	cycle := time.Minute
	for _, optional := range []bool{false, true} {
		name := "money-lane"
		if optional {
			name = "market-rates"
		}
		task := Task{Name: name, Timeout: time.Second, CycleDelay: &cycle, Optional: optional, Do: func(context.Context) error { return nil }}
		if !recordsHealth(task) {
			t.Fatal("optional task lost durable health")
		}
		if err := Schedule(scheduler, nil, task); err != nil {
			t.Fatal(err)
		}
	}
	for _, job := range scheduler.Jobs() {
		required := slices.Contains(job.Tags(), RecurringLaneTag)
		if required != (job.Name() == "money-lane") {
			t.Fatalf("wrong readiness classification: %s %v", job.Name(), job.Tags())
		}
	}
}
