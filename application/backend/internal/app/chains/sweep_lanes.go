package chains

import (
	"cmp"
	"context"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/sweeps"
	"fiatless/internal/tasks"
)

// *_SWEEP_ENABLED composes a family's sweep instance and planner. PollInterval: tests only.
type (
	evmSweepConfig struct {
		Enabled      bool `env:"EVM_SWEEP_ENABLED, default=false"`
		PollInterval time.Duration
	}
	tronSweepConfig struct {
		Enabled      bool `env:"TRON_SWEEP_ENABLED, default=false"`
		PollInterval time.Duration
	}
	solanaSweepConfig struct {
		Enabled      bool `env:"SOLANA_SWEEP_ENABLED, default=false"`
		PollInterval time.Duration
	}
	xrplSweepConfig struct {
		Enabled      bool `env:"XRPL_SWEEP_ENABLED, default=false"`
		PollInterval time.Duration
	}
)

const (
	// A network with no auto sweep interval is planned at every tick.
	sweepPlannerPollInterval = 30 * time.Second
	// A pass reads the node once or more per wallet; one its deadline cuts resumes at the next tick.
	sweepPlannerTimeout = 5 * time.Minute
)

func sweepPlannerTask(chain string, planner *sweeps.Planner, poll time.Duration) tasks.Task {
	cycle := cmp.Or(poll, sweepPlannerPollInterval)
	return tasks.Task{
		Name: "canonical-" + chain + "-sweep-planner", Timeout: sweepPlannerTimeout, CycleDelay: &cycle,
		Do: planner.Tick,
	}
}

// Sweep now: a planner pass past the network's switch and interval, never past the fresh gate.
type plannerSweepOpener struct{ *sweeps.Planner }

func (o plannerSweepOpener) QueueSessionsNow(ctx context.Context, networkID uuid.UUID) error {
	_, err := o.RunNow(ctx, networkID)
	return err
}

func plannerOpeners(planner *sweeps.Planner, networkIDs ...uuid.UUID) map[uuid.UUID]SweepSessionOpener {
	if planner == nil {
		return nil
	}
	openers := make(map[uuid.UUID]SweepSessionOpener, len(networkIDs))
	for _, id := range networkIDs {
		openers[id] = plannerSweepOpener{planner}
	}
	return openers
}
