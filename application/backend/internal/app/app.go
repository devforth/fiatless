// Package app is the composition root; New loops over the chain modules and never names a concrete chain.
package app

import (
	"context"
	"errors"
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
	"fiatless/internal/rates"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/withdrawalreaper"
)

type App struct {
	Config             *config.Config
	Repositories       *repositories.Repositories
	DynamicEVMProfiles *runtimeconfig.DynamicProfileCatalog

	Chains []chains.Chain

	Scheduler gocron.Scheduler
	Rates     *rates.Store
	RatesTask *tasks.Task
	// A process-local trigger; the PostgreSQL lease stays authoritative across replicas.
	DepositWalletAllocationTask *tasks.Task
	WithdrawalExhaustionTask    *tasks.Task

	WebhookDeliveryTask       *tasks.Task
	DepositWalletAddressTypes map[uuid.UUID]string

	// Absent from Chains looks like never configured, so readiness and the console report these.
	ChainFailures []ChainFailure
}

type ChainFailure struct {
	Chain string
	Err   error
}

func New(ctx context.Context, cfg *config.Config) (*App, error) {
	if cfg == nil {
		return nil, fmt.Errorf("application config is required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate application config: %w", err)
	}
	// Only dynamic EVM networks read the catalog: a nil one leaves each of them out, not the process.
	dynamicEVMProfiles, catalogErr := runtimeconfig.ParseDynamicProfileCatalog(
		cfg.DynamicEVM.SignerProfilesJSON,
		cfg.DynamicEVM.NodeProfilesJSON,
		cfg.DynamicEVM.IndexerProfilesJSON,
		cfg.DynamicEVM.AllowPrivateRPC,
	)
	applog.Init(cfg.Mode != config.ModeMainnet, slog.LevelInfo)

	database, err := db.Connect(ctx, cfg.Database.ConnectionString())
	if err != nil {
		return nil, err
	}
	applog.L().Info("database connection established")

	repos := repositories.NewRepositories(database)
	// Before anything is scheduled, so every task records its heartbeat.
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
	if catalogErr != nil {
		a.leaveOut("dynamic EVM profile catalog", catalogErr)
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
	// A chain's own configuration or Init failing leaves out that chain; MODE and the database stay fatal.
	readable := make([]chains.Chain, 0, len(configuredChains))
	for _, chain := range configuredChains {
		if err := envconfig.Process(ctx, chain.Config()); err != nil {
			a.leaveOut(chain.Name(), fmt.Errorf("read configuration: %w", err))
			continue
		}
		// MODE is owned by the validated root config; apply it before anything resolves a network, disabled chains too.
		if err := chain.ApplyProcessMode(cfg.Mode); err != nil {
			return nil, fmt.Errorf("apply %s process mode: %w", chain.Name(), err)
		}
		readable = append(readable, chain)
	}

	for _, chain := range readable {
		enabled, err := chain.Init(deps)
		if err != nil {
			a.leaveOut(chain.Name(), fmt.Errorf("initialize: %w", err))
			continue
		}
		if !enabled {
			applog.L().Info("chain not configured, skipping", "chain", chain.Name())
			continue
		}
		a.Chains = append(a.Chains, chain)
	}

	// After every chain initializes, before the wallet worker is built; a failing chain is dropped, not fatal.
	provisioned := make([]chains.Chain, 0, len(a.Chains))
	for _, chain := range a.Chains {
		if err := composeChain(ctx, repos, chain); err != nil {
			a.leaveOut(chain.Name(), err)
			continue
		}
		provisioned = append(provisioned, chain)
	}
	a.Chains = provisioned
	// Also from a chain Init left disabled: every one of its networks may have been left out.
	for _, chain := range configuredChains {
		if reporter, ok := chain.(chains.NetworkFailureReporter); ok {
			for _, err := range reporter.NetworkFailures() {
				a.ChainFailures = append(a.ChainFailures, ChainFailure{Chain: chain.Name(), Err: err})
			}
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
	a.Rates, err = rates.NewStore(database)
	if err != nil {
		return nil, fmt.Errorf("compose rates store: %w", err)
	}
	a.RatesTask = buildRatesTask(a.Rates, cfg.Rates)

	return a, nil
}

// Absent from Chains looks like never configured, so the reason is kept for readiness.
func (a *App) leaveOut(chain string, err error) {
	a.ChainFailures = append(a.ChainFailures, ChainFailure{Chain: chain, Err: err})
	applog.L().Error("chain did not compose; the process continues without it",
		"chain", chain, "error", err)
}

// Checked alone: the router panics on a store error and StartTasks refuses a bad task set, either taking every chain down.
func composeChain(ctx context.Context, repos *repositories.Repositories, chain chains.Chain) error {
	if provisioner, ok := chain.(chains.Provisioner); ok {
		if err := provisioner.Provision(ctx); err != nil {
			return err
		}
	}
	if provider, ok := chain.(chains.TaskProvider); ok {
		provided := provider.Tasks()
		if validator, ok := chain.(chains.TaskSetValidator); ok {
			if err := validator.ValidateTasks(provided); err != nil {
				return fmt.Errorf("validate tasks: %w", err)
			}
		}
		if len(provided) == 0 {
			return errors.New("composed no tasks")
		}
	}
	only := []chains.Chain{chain}
	capabilities, err := chains.CollectPublicAssetCapabilities(only, true)
	if err != nil {
		return err
	}
	if _, err := repositories.NewExternalAPIStore(
		repos.Blockchain, chains.EnabledBlockchainIDs(only), nil, capabilities,
	); err != nil {
		return fmt.Errorf("public API capabilities: %w", err)
	}
	return nil
}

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

const composedChainsLock = "fiatless:chains.is_active"

// Shared by every replica and joined by money selectors: raise what this replica composed; lower only a
// seeded family nothing ever provisioned (a staged dynamic chain stays the operator's).
func markComposedChains(ctx context.Context, database *gorm.DB, enabled []chains.Chain) error {
	composed := chains.EnabledBlockchainIDs(enabled)
	seeded := make([]uuid.UUID, 0, len(constants.Chains))
	for _, family := range constants.Chains {
		seeded = append(seeded, family.ChainID())
	}
	err := database.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Serialized: a replica must not lower a family on a read taken before another raised it.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`, composedChainsLock).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE chains SET is_active = true, updated_at = CURRENT_TIMESTAMP
			 WHERE NOT is_active
			   AND id IN (SELECT chain_id FROM blockchains WHERE id IN ?)
		`, composed).Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE chains SET is_active = false, updated_at = CURRENT_TIMESTAMP
			 WHERE is_active AND id IN ?
			   AND NOT EXISTS (
			       SELECT 1 FROM blockchains
			         JOIN chain_runtime_identities AS identity ON identity.blockchain_id = blockchains.id
			        WHERE blockchains.chain_id = chains.id)
		`, seeded).Error
	})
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
