// Package app is the composition root for the fiatless backend. It owns the
// dependency graph that used to live in the package-level globals of
// internal/vars: the database-backed repositories, the configured chains and
// the background task system.
//
// App is constructed exactly once by cmd/fiatless. Each supported blockchain is
// a self-contained module in internal/app/chains; New simply loops over them,
// loads each one's config and wires it up. Nothing here names a concrete chain.
package app

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"

	"fiatless/internal/app/chains"
	"fiatless/internal/applog"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/db"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
)

// App holds every long-lived service the process needs. It is the single,
// explicit replacement for the former internal/vars globals.
//
// Chains holds only the chains the configuration enabled; the router and task
// scheduler iterate over it and probe each chain for optional HTTP routes and
// background tasks, so neither needs to know which chains exist.
type App struct {
	Config       *config.Config
	Repositories *repositories.Repositories

	Chains []chains.Chain

	Scheduler   gocron.Scheduler
	TaskFactory *tasks.TaskFactory

	// TokenBlockchainIDs is the set of blockchain IDs the cross-chain token
	// endpoints (/api/v1/tokens) filter by. It is the union of every chain's
	// config-derived blockchain IDs, enabled or not, so the filter is stable.
	TokenBlockchainIDs []uuid.UUID
}

// New connects the database, seeds reference data and wires up every chain the
// configuration enables. It returns an error instead of crashing so the caller
// (main) owns the process lifecycle.
func New(ctx context.Context, cfg *config.Config) (*App, error) {
	// Configure the process-wide structured logger before anything logs: text in
	// dev (testnet), JSON in prod (mainnet).
	applog.Init(cfg.Mode != config.ModeMainnet, slog.LevelInfo)

	database, err := db.Connect(ctx, cfg.Database.ConnectionString())
	if err != nil {
		return nil, err
	}
	applog.L().Info("database connection established")

	repos := repositories.NewRepositories(database)
	if err := initDatabaseVariables(ctx, repos); err != nil {
		return nil, err
	}

	scheduler, err := gocron.NewScheduler()
	if err != nil {
		return nil, fmt.Errorf("create task scheduler: %w", err)
	}

	a := &App{
		Config:       cfg,
		Repositories: repos,
		TaskFactory:  tasks.NewTaskFactory(),
		Scheduler:    scheduler,
	}

	deps := chains.Deps{Repos: repos, Scheduler: a.Scheduler, TaskFactory: a.TaskFactory}

	for _, chain := range chains.All() {
		// Each chain owns its config schema; the orchestrator owns the loader.
		if err := envconfig.Process(ctx, chain.Config()); err != nil {
			return nil, fmt.Errorf("%s config: %w", chain.Name(), err)
		}
		// Collected from every chain (not just the enabled ones) so the token
		// filter is independent of which mnemonics happen to be configured.
		a.TokenBlockchainIDs = append(a.TokenBlockchainIDs, chain.BlockchainIDs()...)

		enabled, err := chain.Init(deps)
		if err != nil {
			return nil, fmt.Errorf("init %s: %w", chain.Name(), err)
		}
		if !enabled {
			applog.L().Info("chain not configured, skipping", "chain", chain.Name())
			continue
		}
		a.Chains = append(a.Chains, chain)
	}

	return a, nil
}

func initDatabaseVariables(ctx context.Context, repositories *repositories.Repositories) error {
	if err := constants.InitDatabaseData(ctx, repositories); err != nil {
		return fmt.Errorf("failed to initialize database data: %w", err)
	}

	applog.L().Info("database initialization completed")
	return nil
}
