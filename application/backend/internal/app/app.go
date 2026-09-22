// Package app is the composition root for the fiatless backend: the
// database-backed repositories, the configured chains and the background task
// system. App is constructed once by cmd/fiatless; New loops over the chain
// modules in internal/app/chains and never names a concrete chain.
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
	"fiatless/internal/rates"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/withdrawalreaper"
)

// App holds every long-lived service the process needs. Chains holds only the
// chains the configuration enabled; the router and scheduler probe each for
// optional capabilities and tasks.
type App struct {
	Config             *config.Config
	Repositories       *repositories.Repositories
	DynamicEVMProfiles *runtimeconfig.DynamicProfileCatalog

	Chains []chains.Chain

	Scheduler gocron.Scheduler
	Rates     *rates.Store
	RatesTask *tasks.Task
	// DepositWalletAllocationTask is a process-local scheduler trigger; the
	// PostgreSQL lease stays authoritative across replicas.
	DepositWalletAllocationTask *tasks.Task
	// WithdrawalExhaustionTask closes withdrawals that spent every attempt; no
	// lane claims such a row, so without this it sits queued forever.
	WithdrawalExhaustionTask *tasks.Task

	// WebhookDeliveryTask is nil when no signing key is configured; delivery is
	// then off for this deployment rather than sending unsigned callbacks.
	WebhookDeliveryTask *tasks.Task
	// DepositWalletAddressTypes is the runtime capability map POST /wallets
	// admits against; a network absent from it cannot accept allocation commands.
	DepositWalletAddressTypes map[uuid.UUID]string

	// ChainFailures names every configured chain that could not provision, with
	// the reason. Such a chain is absent from Chains, so nothing schedules work
	// against it and the public API will not hand out an address for it -- but
	// absent is indistinguishable from never-configured, and a lane that is
	// silently not running is this system's worst failure shape. This is what
	// makes it say so: readiness reports it and the console renders the chain
	// as not composed.
	ChainFailures []ChainFailure
}

// ChainFailure is one configured chain that did not compose.
type ChainFailure struct {
	Chain string
	Err   error
}

// New connects the database, seeds reference data and wires up every chain the
// configuration enables; the caller (main) owns the process lifecycle.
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
	// Text logs on testnet, JSON on mainnet.
	applog.Init(cfg.Mode != config.ModeMainnet, slog.LevelInfo)

	database, err := db.Connect(ctx, cfg.Database.ConnectionString())
	if err != nil {
		return nil, err
	}
	applog.L().Info("database connection established")

	repos := repositories.NewRepositories(database)
	// Before anything is scheduled: every task records its heartbeat into
	// task_health, and /readyz refuses traffic when a money lane stops beating.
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
		// MODE has one owner, the validated root config; applied before anything
		// can resolve a network, disabled chains included.
		if err := chain.ApplyProcessMode(cfg.Mode); err != nil {
			return nil, fmt.Errorf("apply %s process mode: %w", chain.Name(), err)
		}
	}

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

	// Provision runs after every chain is initialized and before the
	// deposit-wallet worker is built, so a chain's activation hook exists before
	// the allocation store and no money worker starts against a partial runtime.
	//
	// A chain that cannot provision does NOT take the process with it. It is
	// dropped from a.Chains, and a.Chains is what every consumer reads: the task
	// collector, the router, readiness, and the public API store. So nothing
	// schedules work against it, and POST /wallets refuses an address on that
	// network rather than handing out one nothing is watching. markComposedChains
	// then clears its chains.is_active, which the console renders as not composed.
	//
	// It used to return the error, which main.go turns into log.Fatalf. Measured
	// 2026-09-22: three unrelated failures inside one hour -- a Solana provider's
	// monthly cap, a four-day-old image against a current override, and an EVM
	// sweep policy naming a token not yet admitted -- and every one of them took
	// the whole backend down. The first had been crash-looping 1,919 times and
	// had frozen four healthy chains for three days. The blast radius is the
	// defect; each individual refusal was correct.
	provisioned := make([]chains.Chain, 0, len(a.Chains))
	for _, chain := range a.Chains {
		provisioner, ok := chain.(chains.Provisioner)
		if !ok {
			provisioned = append(provisioned, chain)
			continue
		}
		if err := provisioner.Provision(ctx); err != nil {
			a.ChainFailures = append(a.ChainFailures,
				ChainFailure{Chain: chain.Name(), Err: err})
			applog.L().Error(
				"chain did not compose; the process continues without it",
				"chain", chain.Name(), "error", err)
			continue
		}
		provisioned = append(provisioned, chain)
	}
	a.Chains = provisioned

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

// PublicAPIStore builds the chain-neutral public API store server.NewRouter
// hands to publicapi.NewHandler. It lives on App because every input is a
// runtime fact only the composed application holds: which chains initialized,
// whether this replica runs the deposit-wallet worker, and its address types.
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
// withdrawals whose attempts are spent; nil when no chain is enabled.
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
// deployment": every sweep and outbound selector joins on it, and the seed sets
// it true for every family. A chain row is active when at least one of its
// networks composed a runtime here; every other row goes false.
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
