package chains

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/ops"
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

// The asset keys each network of a lane sweeps now, for the public API. Read at the lane's start and before each
// planner pass, the networks' default policies written first, so no change waits for a restart.
type sweptAssets struct {
	db   *gorm.DB
	ids  []uuid.UUID
	keys atomic.Pointer[map[uuid.UUID][]string]
}

func newSweptAssets(ctx context.Context, db *gorm.DB, chain string, ids ...uuid.UUID) (*sweptAssets, error) {
	if db == nil {
		return nil, errors.New("the swept assets need a database")
	}
	swept := &sweptAssets{db: db, ids: ids}
	if err := swept.refresh(ctx); err != nil {
		return nil, err
	}
	if len(*swept.keys.Load()) == 0 {
		applog.L().Warn("sweeping is on and no asset sweeps yet, so nothing is consolidated: an asset with no default "+
			"waits for a minimum, set on its network page, the native asset's first; "+
			"it applies at the next tick", "chain", chain)
	}
	return swept, nil
}

// None while the network's auto sweep is off.
func (s *sweptAssets) of(networkID uuid.UUID) []string { return (*s.keys.Load())[networkID] }

// A failed read keeps the last keys and fails the pass; a failed write of the defaults is logged, never fatal.
func (s *sweptAssets) refresh(ctx context.Context) error {
	if _, err := ops.ReconcileSweepDefaults(ctx, s.db, s.ids, sweeps.DefaultSweepPolicy,
		sweeps.ValidateEnteredPolicy); err != nil {
		applog.L().Error("could not write the default sweep policies; the next tick tries again",
			"network_ids", s.ids, "error", err)
	}
	var rows []struct {
		BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
		AssetKey     string    `gorm:"column:asset_key"`
	}
	// A row switched off, or a quarantined asset's, is kept and advertises nothing.
	if err := s.db.WithContext(ctx).Raw(`
		SELECT policy.blockchain_id, asset.asset_key
		  FROM chain_sweep_policies AS policy
		  JOIN chain_assets AS asset ON asset.id = policy.chain_asset_id AND asset.blockchain_id = policy.blockchain_id
		 WHERE policy.blockchain_id IN ? AND policy.enabled AND asset.state = 'active'
		   AND NOT EXISTS (SELECT 1 FROM chain_sweep_switches AS switch
		                    WHERE switch.blockchain_id = policy.blockchain_id AND NOT switch.enabled)
	`, s.ids).Scan(&rows).Error; err != nil {
		return fmt.Errorf("read the assets the networks sweep: %w", err)
	}
	keys := make(map[uuid.UUID][]string, len(s.ids))
	for _, row := range rows {
		keys[row.BlockchainID] = append(keys[row.BlockchainID], row.AssetKey)
	}
	s.keys.Store(&keys)
	return nil
}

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
