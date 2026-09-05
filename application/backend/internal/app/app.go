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

	"gorm.io/gorm"

	"fiatless/internal/app/chains"
	"fiatless/internal/applog"
	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/db"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/withdrawalreaper"
)

// App holds every long-lived service the process needs. It is the single,
// explicit replacement for the former internal/vars globals.
//
// Chains holds only the chains the configuration enabled; the router and task
// scheduler iterate over it and probe each chain for optional HTTP routes and
// background tasks, so neither needs to know which chains exist.
type App struct {
	Config             *config.Config
	Repositories       *repositories.Repositories
	DynamicEVMProfiles *runtimeconfig.DynamicProfileCatalog

	Chains []chains.Chain

	Scheduler gocron.Scheduler
	// DepositWalletAllocationTask is a process-local scheduler trigger backed
	// by PostgreSQL leases. Singleton scheduling avoids local overlap while the
	// DB lease remains authoritative across replicas.
	DepositWalletAllocationTask *tasks.Task
	// WithdrawalExhaustionTask closes withdrawals that spent every attempt. It
	// is chain-neutral: each lane refuses to claim such a row, so without this
	// nothing owns it and it sits queued forever.
	WithdrawalExhaustionTask *tasks.Task

	// WebhookDeliveryTask is nil when no signing key is configured; delivery is
	// then off for this deployment rather than sending unsigned callbacks.
	WebhookDeliveryTask *tasks.Task
	// DepositWalletAddressTypes is the immutable runtime capability map used by
	// POST /wallets. A network absent from the map cannot accept allocation
	// commands, including when the worker is explicitly disabled.
	DepositWalletAddressTypes map[uuid.UUID]string

	// TokenBlockchainIDs is the set of blockchain IDs the cross-chain token
	// endpoints (/api/v1/tokens) filter by. It is the union of every chain's
	// config-derived blockchain IDs, enabled or not, so the filter is stable.
	TokenBlockchainIDs []uuid.UUID
}

// New connects the database, seeds reference data and wires up every chain the
// configuration enables. It returns an error instead of crashing so the caller
// (main) owns the process lifecycle.
func New(ctx context.Context, cfg *config.Config) (*App, error) {
	if cfg == nil {
		return nil, fmt.Errorf("application config is required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate application config: %w", err)
	}
	dynamicEVMProfiles, err := runtimeconfig.ParseDynamicProfileCatalog(
		cfg.DynamicEVM.SignerProfilesJSON,
		cfg.DynamicEVM.NodeProfilesJSON,
		cfg.DynamicEVM.IndexerProfilesJSON,
		cfg.DynamicEVM.AllowPrivateRPC,
	)
	if err != nil {
		return nil, fmt.Errorf("parse dynamic EVM profile catalog: %w", err)
	}
	// Configure the process-wide structured logger before anything logs: text in
	// dev (testnet), JSON in prod (mainnet).
	applog.Init(cfg.Mode != config.ModeMainnet, slog.LevelInfo)

	database, err := db.Connect(ctx, cfg.Database.ConnectionString())
	if err != nil {
		return nil, err
	}
	applog.L().Info("database connection established")

	repos := repositories.NewRepositories(database)
	// Before anything can be scheduled: every scheduled task records its own
	// last start, success and failure into task_health, and /readyz refuses
	// traffic when a money lane stops heart-beating. Wired here rather than
	// threaded through each chain's task constructor — the write belongs to the
	// task runner, not to any lane.
	tasks.UseHeartbeats(database)
	if err := initDatabaseVariables(ctx, repos); err != nil {
		return nil, err
	}

	scheduler, err := gocron.NewScheduler()
	if err != nil {
		return nil, fmt.Errorf("create task scheduler: %w", err)
	}

	a := &App{
		Config:             cfg,
		Repositories:       repos,
		DynamicEVMProfiles: dynamicEVMProfiles,
		Scheduler:          scheduler,
	}

	deps := chains.Deps{
		Context: ctx, Mode: cfg.Mode, Repos: repos, Scheduler: a.Scheduler,
		DB:                         database,
		DynamicEVMProfiles:         dynamicEVMProfiles,
		DynamicEVMAdmissionTimeout: config.DynamicEVMAdmissionTimeout,
		DynamicEVMMaxNetworks:      config.DynamicEVMMaxNetworks,
		DynamicEVMAllowPrivateRPC:  cfg.DynamicEVM.AllowPrivateRPC,
	}

	configuredChains := chains.All()
	for _, chain := range configuredChains {
		// Each chain owns its config schema; the orchestrator owns the loader.
		if err := envconfig.Process(ctx, chain.Config()); err != nil {
			return nil, fmt.Errorf("%s config: %w", chain.Name(), err)
		}
		// MODE has exactly one owner: the validated root config. Apply it before
		// BlockchainIDs, endpoint defaults, or Init can resolve a network. This
		// also covers disabled chains retained in the token reference catalog.
		if err := chain.ApplyProcessMode(cfg.Mode); err != nil {
			return nil, fmt.Errorf("apply %s process mode: %w", chain.Name(), err)
		}
	}
	// Collected from every chain (not just enabled chains) only after root mode
	// injection. The helper de-duplicates and sorts the IDs, keeping the token
	// filter stable across mnemonic rotation and chain registration order.
	a.TokenBlockchainIDs = chains.ConfiguredBlockchainIDs(configuredChains)

	for _, chain := range configuredChains {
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

	// Explicit, context-bound startup transition for chains that need one (the
	// canonical EVM runtime verifies node identity and freezes its authoritative
	// H/H+1 checkpoint). It runs after every chain is initialized and before the
	// deposit-wallet worker is built, so a chain's activation hook exists before
	// the allocation store is created and no money worker ever starts against a
	// partially provisioned runtime.
	for _, chain := range a.Chains {
		provisioner, ok := chain.(chains.Provisioner)
		if !ok {
			continue
		}
		if err := provisioner.Provision(ctx); err != nil {
			return nil, fmt.Errorf("provision %s: %w", chain.Name(), err)
		}
	}

	if err := markComposedChains(ctx, database, a.Chains); err != nil {
		return nil, err
	}

	a.DepositWalletAllocationTask, a.DepositWalletAddressTypes, err = buildDepositWalletAllocationTask(ctx, database, a.Chains)
	if err != nil {
		return nil, err
	}

	a.WebhookDeliveryTask, err = buildWebhookDeliveryTask(database, cfg.Webhooks, "")
	if err != nil {
		return nil, err
	}

	a.WithdrawalExhaustionTask, err = buildWithdrawalExhaustionTask(database, a.Chains)
	if err != nil {
		return nil, err
	}

	return a, nil
}

// PublicAPIStore builds the chain-neutral public API store this deployment
// serves every merchant command from. server.NewRouter calls it and hands the
// result to publicapi.NewHandler.
//
// It lives on App, and nothing may restate it, because every input is a runtime
// fact only the composed application holds: which chain modules actually
// initialized, whether THIS replica runs the deposit-wallet worker, and the
// address types that worker's allocators derive. A test that rebuilds the store
// from a fixture instead is testing its fixture — the divergence a public asset
// admission matrix exists to rule out.
func (a *App) PublicAPIStore() (*repositories.SQLExternalAPIStore, error) {
	runtimeAssetCapabilities, err := chains.CollectPublicAssetCapabilities(
		a.Chains,
		a.DepositWalletAllocationTask != nil,
	)
	if err != nil {
		return nil, fmt.Errorf("collect chain-neutral API capabilities: %w", err)
	}
	store, err := repositories.NewExternalAPIStore(
		a.Repositories.Blockchain,
		chains.EnabledBlockchainIDs(a.Chains),
		a.DepositWalletAddressTypes,
		runtimeAssetCapabilities,
	)
	if err != nil {
		return nil, fmt.Errorf("initialize chain-neutral API store: %w", err)
	}
	return store, nil
}

// buildWithdrawalExhaustionTask composes the chain-neutral lane that closes
// withdrawals whose attempts are spent. It returns nil when no chain is
// enabled, which is the only configuration with nothing for it to do.
func buildWithdrawalExhaustionTask(
	database *gorm.DB, enabled []chains.Chain,
) (*tasks.Task, error) {
	networkIDs := chains.EnabledBlockchainIDs(enabled)
	if len(networkIDs) == 0 {
		return nil, nil
	}
	store, err := withdrawalreaper.NewStore(database)
	if err != nil {
		return nil, fmt.Errorf("compose the withdrawal exhaustion lane: %w", err)
	}
	task := store.Task(withdrawalreaper.Config{NetworkIDs: networkIDs})
	return &task, nil
}

// markComposedChains makes chains.is_active mean "composed in the running
// deployment". Every sweep and outbound selector joins on it, and the seed sets
// it true for all six families, so without this writer the column reported six
// live chains whatever the process actually ran. A chain row is active when at
// least one of its networks composed a runtime here; every other row, including
// one left true by an earlier deployment, goes false in the same statement.
func markComposedChains(ctx context.Context, database *gorm.DB, enabled []chains.Chain) error {
	err := database.WithContext(ctx).Exec(`
		UPDATE chains
		   SET is_active = EXISTS (
		           SELECT 1 FROM blockchains
		            WHERE blockchains.chain_id = chains.id AND blockchains.id IN ?),
		       updated_at = CURRENT_TIMESTAMP
	`, chains.EnabledBlockchainIDs(enabled)).Error
	if err != nil {
		return fmt.Errorf("mark the composed chains active: %w", err)
	}
	return nil
}

func initDatabaseVariables(ctx context.Context, repositories *repositories.Repositories) error {
	if err := constants.InitDatabaseData(ctx, repositories); err != nil {
		return fmt.Errorf("failed to initialize database data: %w", err)
	}

	applog.L().Info("database initialization completed")
	return nil
}
