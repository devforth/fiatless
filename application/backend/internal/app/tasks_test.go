package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"fiatless/internal/app/chains"
	"fiatless/internal/config"
	"fiatless/internal/tasks"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
)

type taskTestChain struct {
	name  string
	tasks func() []tasks.Task
}

func (c taskTestChain) Name() string                       { return c.name }
func (c taskTestChain) Config() any                        { return nil }
func (c taskTestChain) ApplyProcessMode(config.Mode) error { return nil }
func (c taskTestChain) BlockchainIDs() []uuid.UUID         { return nil }
func (c taskTestChain) Init(chains.Deps) (bool, error) {
	return true, nil
}
func (c taskTestChain) Tasks() []tasks.Task { return c.tasks() }

func validTask(name string) tasks.Task {
	delay := time.Second
	return tasks.Task{
		Name: name, Timeout: time.Second, CycleDelay: &delay,
		Do: func(context.Context) error { return nil },
	}
}

func TestSafeProviderTasksReturnsPanicAsError(t *testing.T) {
	chain := taskTestChain{name: "panic", tasks: func() []tasks.Task { panic("boom") }}
	got, err := safeProviderTasks(chain)
	if err == nil || !strings.Contains(err.Error(), "boom") || got != nil {
		t.Fatalf("safeProviderTasks = %#v, %v; want nil panic error", got, err)
	}
}

func TestValidatePlannedTasks(t *testing.T) {
	if err := validatePlannedTasks([]tasks.Task{validTask("one"), validTask("two")}); err != nil {
		t.Fatalf("valid tasks: %v", err)
	}
	for name, planned := range map[string][]tasks.Task{
		"blank":        {validTask("")},
		"duplicate":    {validTask("same"), validTask("same")},
		"nil function": {{Name: "nil", Timeout: time.Second}},
		"zero timeout": {{Name: "timeout", Do: func(context.Context) error { return nil }}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validatePlannedTasks(planned); err == nil {
				t.Fatal("invalid task set was accepted")
			}
		})
	}
}

type validatingTaskChain struct {
	taskTestChain
	validate func([]tasks.Task) error
}

func (c validatingTaskChain) ValidateTasks(got []tasks.Task) error {
	return c.validate(got)
}

func TestStartTasksPlansBeforeScheduling(t *testing.T) {
	tests := []struct {
		name   string
		chains []chains.Chain
	}{
		{
			name: "provider panic",
			chains: []chains.Chain{taskTestChain{
				name: "panic", tasks: func() []tasks.Task { panic("boom") },
			}},
		},
		{
			name: "empty provider",
			chains: []chains.Chain{taskTestChain{
				name: "empty", tasks: func() []tasks.Task { return nil },
			}},
		},
		{
			name: "validator failure",
			chains: []chains.Chain{validatingTaskChain{
				taskTestChain: taskTestChain{name: "canonical", tasks: func() []tasks.Task { return nil }},
				validate:      func([]tasks.Task) error { return context.Canceled },
			}},
		},
		{
			name: "duplicate names",
			chains: []chains.Chain{
				taskTestChain{name: "one", tasks: func() []tasks.Task { return []tasks.Task{validTask("same")} }},
				taskTestChain{name: "two", tasks: func() []tasks.Task { return []tasks.Task{validTask("same")} }},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scheduler, err := gocron.NewScheduler()
			if err != nil {
				t.Fatalf("new scheduler: %v", err)
			}
			app := &App{Scheduler: scheduler, Chains: test.chains}
			if err := app.StartTasks(); err == nil {
				t.Fatal("StartTasks accepted an unsafe task plan")
			}
			if jobs := scheduler.Jobs(); len(jobs) != 0 {
				t.Fatalf("scheduled %d jobs before rejecting plan", len(jobs))
			}
		})
	}
}

func TestStartTasksAllowsEmptyAPIOnlyPlan(t *testing.T) {
	scheduler, err := gocron.NewScheduler()
	if err != nil {
		t.Fatalf("new scheduler: %v", err)
	}
	app := &App{Scheduler: scheduler}
	if err := app.StartTasks(); err != nil {
		t.Fatalf("StartTasks empty plan: %v", err)
	}
	if jobs := scheduler.Jobs(); len(jobs) != 0 {
		t.Fatalf("empty plan scheduled %d jobs", len(jobs))
	}
	if err := scheduler.Shutdown(); err != nil {
		t.Fatalf("shutdown scheduler: %v", err)
	}
}

var (
	_ chains.Chain            = taskTestChain{}
	_ chains.TaskProvider     = taskTestChain{}
	_ chains.TaskSetValidator = validatingTaskChain{}
)
