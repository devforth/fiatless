package app

import (
	"context"
	"fmt"
	"time"

	"fiatless/internal/app/chains"
	appconfig "fiatless/internal/config"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func buildDepositWalletAllocationTask(ctx context.Context, db *gorm.DB, enabled []chains.Chain) (*tasks.Task, map[uuid.UUID]string, error) {
	config := walletallocation.Config{}
	if err := appconfig.ReadSettings(ctx, &config); err != nil {
		return nil, nil, fmt.Errorf("deposit wallet worker config: %w", err)
	}
	if err := config.Validate(); err != nil {
		return nil, nil, fmt.Errorf("deposit wallet worker config: %w", err)
	}
	registry, err := chains.DepositWalletAllocatorRegistry(enabled)
	if err != nil {
		return nil, nil, err
	}
	capabilities := registry.AddressTypes()
	if !config.Enabled {
		// The flag controls local execution, not API admission: an API-only replica still enqueues work.
		return nil, capabilities, nil
	}
	// Routed by network, so one chain's hook cannot reject another chain's allocation.
	hook, err := collectActivationHook(enabled)
	if err != nil {
		return nil, nil, err
	}
	var hooks []walletallocation.ActivationHook
	if hook != nil {
		hooks = append(hooks, hook)
	}
	store, err := walletallocation.NewSQLStore(db, hooks...)
	if err != nil {
		return nil, nil, err
	}
	worker, err := walletallocation.NewWorker(store, registry, config)
	if err != nil {
		return nil, nil, fmt.Errorf("build deposit wallet worker: %w", err)
	}
	// The worker's resolved config: the loaded one has zero timings.
	resolved := worker.Config()
	cycle := resolved.PollPeriod
	return &tasks.Task{
		Name: "deposit-wallet-allocation", Timeout: resolved.AttemptTimeout,
		CycleDelay: &cycle, Do: worker.ProcessNext,
	}, capabilities, nil
}

func collectActivationHook(enabled []chains.Chain) (walletallocation.ActivationHook, error) {
	router := networkActivationHooks{byNetwork: make(map[uuid.UUID]walletallocation.ActivationHook)}
	owners := make(map[uuid.UUID]string)
	for _, chain := range enabled {
		provider, ok := chain.(chains.ActivationHookProvider)
		if !ok {
			continue
		}
		contributed := provider.ActivationHook()
		if contributed == nil {
			continue
		}
		networkIDs := chains.EnabledBlockchainIDs([]chains.Chain{chain})
		if len(networkIDs) == 0 {
			return nil, fmt.Errorf("chain %s contributes a wallet activation hook without a runtime network", chain.Name())
		}
		for _, networkID := range networkIDs {
			if owner, duplicate := owners[networkID]; duplicate {
				return nil, fmt.Errorf(
					"chains %s and %s both contribute a wallet activation hook for network %s",
					owner, chain.Name(), networkID,
				)
			}
			router.byNetwork[networkID] = contributed
			owners[networkID] = chain.Name()
		}
	}
	if len(router.byNetwork) == 0 {
		return nil, nil
	}
	return router, nil
}

type networkActivationHooks struct {
	byNetwork map[uuid.UUID]walletallocation.ActivationHook
}

func (r networkActivationHooks) WalletActivated(
	ctx context.Context,
	tx *gorm.DB,
	job walletallocation.Job,
	allocation walletallocation.Allocation,
	now time.Time,
) error {
	hook := r.byNetwork[job.BlockchainID]
	if hook == nil {
		return nil
	}
	return hook.WalletActivated(ctx, tx, job, allocation, now)
}

var _ walletallocation.ActivationHook = networkActivationHooks{}
