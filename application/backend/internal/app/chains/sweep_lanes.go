package chains

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
)

// A family's sweep instance and planner compose wherever its chain does; a network's Auto sweep row is the only
// on and off. PollInterval: tests only.
type (
	evmSweepConfig    struct{ PollInterval time.Duration }
	tronSweepConfig   struct{ PollInterval time.Duration }
	solanaSweepConfig struct{ PollInterval time.Duration }
	xrplSweepConfig   struct{ PollInterval time.Duration }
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

// A network whose sweep lane this process left out, and why: Sweep now refuses it and the network page names it.
type skippedSweepLane string

var errSweepLaneSkipped = errors.New("this network's sweep lane is left out of this process")

func (skippedSweepLane) QueueSessionsNow(context.Context, uuid.UUID) error {
	return errSweepLaneSkipped
}

func (s skippedSweepLane) SweepLaneSkipped() string { return string(s) }

// The planner's networks, or the one network whose lane was left out with a reason.
func plannerOpeners(planner *sweeps.Planner, skipped string, networkIDs ...uuid.UUID) map[uuid.UUID]SweepSessionOpener {
	if planner == nil && skipped == "" {
		return nil
	}
	openers := make(map[uuid.UUID]SweepSessionOpener, len(networkIDs))
	for _, id := range networkIDs {
		if planner == nil {
			openers[id] = skippedSweepLane(skipped)
			continue
		}
		openers[id] = plannerSweepOpener{planner}
	}
	return openers
}
