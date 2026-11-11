// Package app is the composition root; New loops over the chain modules and never names a concrete chain.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"

	"gorm.io/gorm"

	"fiatless/internal/app/chains"
	"fiatless/internal/applog"
	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/db"
	"fiatless/internal/ops"
	"fiatless/internal/rates"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/withdrawalreaper"
)

// How long a stop waits for running tasks; the reference compose's stop_grace_period covers it and the HTTP drain.
const SchedulerStopTimeout = 10 * time.Second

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

	retry retryState
}

type ChainFailure struct {
	Chain string
	Err   error
	// The networks it leaves unwatched; readiness names any other scanned network nothing here runs.
	Networks []uuid.UUID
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
	// Mainnet refuses to start without the key (config.WebhookConfig.Validate).
	if !cfg.Webhooks.Enabled() {
		applog.L().Warn("webhook delivery is off: WEBHOOK_SIGNING_KEY is empty, so no webhook is sent and " +
			"registering an endpoint answers 503 webhooks_unavailable; events wait in outbox_events until " +
			"the key is set and the api is recreated with the new environment")
	}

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
	// Before any lane: a restored or failed-over database holds new money work (the gates check it again).
	if _, err := ops.GuardDatabaseIdentity(ctx, database); err != nil {
		applog.L().Error("the database identity check failed, so this start opened no recovery by itself; "+
			"the claims still compare the identity: run fiatless recovery-status", "error", err)
	}

	scheduler, err := gocron.NewScheduler(gocron.WithStopTimeout(SchedulerStopTimeout))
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
		a.ChainFailures = append(a.ChainFailures, leaveOut("dynamic EVM profile catalog", catalogErr))
	}

	for _, chain := range chains.All() {
		composed, failures, err := a.composeBounded(ctx, chain)
		if err != nil {
			return nil, err
		}
		// Here, not in composition: a retry composes again and would repeat it.
		warnHeldSeeds(cfg.Mode, chains.HeldSeeds(chain))
		a.Chains = append(a.Chains, composed...)
		a.ChainFailures = append(a.ChainFailures, failures...)
	}
	warnHeldSeeds(cfg.Mode, chains.DynamicHeldSeeds(dynamicEVMProfiles, cfg.Mode))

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

// Names the network and setting only: never any part of the seed, its length or a hash.
func warnHeldSeeds(mode config.Mode, held []chains.HeldSeed) {
	for _, seed := range held {
		if mode == config.ModeMainnet {
			applog.L().Warn("this process holds the network's wallet seed phrase: anyone with access "+
				"to this server or its environment can take every deposit and treasury balance on it. "+
				"Keep the host and its secrets to the people who may move these funds; an external "+
				"signer (MPC, HSM or a signing service) is planned",
				"network", seed.Network, "setting", seed.Setting)
		} else if seed.Problem != nil {
			applog.L().Warn("a standard wallet would not restore this network's keys from its seed setting, "+
				"and mainnet refuses such a seed",
				"network", seed.Network, "setting", seed.Setting, "reason", seed.Problem.Error())
		}
	}
}

// Absent from Chains looks like never configured, so the reason is kept for readiness.
func leaveOut(chain string, err error) ChainFailure {
	applog.L().Error("chain did not compose; the process continues without it",
		"chain", chain, "error", err)
	return ChainFailure{Chain: chain, Err: err}
}

func (a *App) chainDeps(ctx context.Context) chains.Deps {
	return chains.Deps{
		Context: ctx, Mode: a.Config.Mode, Repos: a.Repositories, Scheduler: a.Scheduler,
		DB:                         a.Repositories.DB,
		DynamicEVMProfiles:         a.DynamicEVMProfiles,
		DynamicEVMAdmissionTimeout: config.DynamicEVMAdmissionTimeout,
		DynamicEVMMaxNetworks:      config.DynamicEVMMaxNetworks,
		DynamicEVMAllowPrivateRPC:  a.Config.DynamicEVM.AllowPrivateRPC,
	}
}

// Shared with the retry, so what a retry composes a restart composes; a chain's own failure leaves out only it.
func composeChains(
	ctx context.Context, deps chains.Deps, configured []chains.Chain,
) ([]chains.Chain, []ChainFailure, error) {
	var failures []ChainFailure
	drop := func(chain chains.Chain, err error) {
		failure := leaveOut(chain.Name(), err)
		failure.Networks = chainNetworks(chain, deps.Mode)
		failures = append(failures, failure)
		closeChain(chain)
	}
	readable := make([]chains.Chain, 0, len(configured))
	for _, chain := range configured {
		if err := config.ReadSettings(ctx, chain.Config()); err != nil {
			drop(chain, fmt.Errorf("%w: correct it and recreate the api with the new environment", err))
			continue
		}
		// MODE is owned by the validated root config; apply it before anything resolves a network, disabled chains too.
		if err := chain.ApplyProcessMode(deps.Mode); err != nil {
			return nil, nil, fmt.Errorf("apply %s process mode: %w", chain.Name(), err)
		}
		readable = append(readable, chain)
	}

	enabled := make([]chains.Chain, 0, len(readable))
	for _, chain := range readable {
		ok, err := chain.Init(deps)
		if err != nil {
			drop(chain, fmt.Errorf("initialize: %w", err))
			continue
		}
		if !ok {
			applog.L().Info("chain not configured, skipping", "chain", chain.Name())
			continue
		}
		enabled = append(enabled, chain)
	}

	// After every chain initializes, before the wallet worker is built; a failing chain is dropped, not fatal.
	composed := make([]chains.Chain, 0, len(enabled))
	for _, chain := range enabled {
		if err := composeChain(ctx, deps.Repos, chain); err != nil {
			drop(chain, err)
			continue
		}
		composed = append(composed, chain)
	}
	// Also from a chain Init left disabled: every one of its networks may have been left out.
	for _, chain := range configured {
		if reporter, ok := chain.(chains.NetworkFailureReporter); ok {
			for _, err := range reporter.NetworkFailures() {
				failure := ChainFailure{Chain: chain.Name(), Err: err}
				var leftOut *chains.NetworkLeftOut
				if errors.As(err, &leftOut) {
					failure.Networks = []uuid.UUID{leftOut.Network}
				}
				failures = append(failures, failure)
			}
		}
	}
	return composed, failures, nil
}

// Every network a dropped chain would run in this mode; a configuration it could not read left the mode unapplied.
func chainNetworks(chain chains.Chain, mode config.Mode) []uuid.UUID {
	if chain.ApplyProcessMode(mode) != nil {
		return nil
	}
	networks := chain.BlockchainIDs()
	if provider, ok := chain.(chains.RuntimeNetworkProvider); ok {
		networks = append(networks, provider.RuntimeBlockchainIDs()...)
	}
	return networks
}

// A retry builds new clients every attempt, so a chain nothing runs keeps none open.
func closeChain(chain chains.Chain) {
	if closer, ok := chain.(io.Closer); ok {
		_ = closer.Close()
	}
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
