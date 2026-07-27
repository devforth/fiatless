package app

import (
	"context"
	"fmt"
	"slices"
	"time"

	"fiatless/internal/app/chains"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"
)

func buildDepositWalletAllocationTask(ctx context.Context, db *gorm.DB, enabled []chains.Chain) (*tasks.Task, map[uuid.UUID]string, error) {
	config := walletallocation.Config{}
	if err := envconfig.Process(ctx, &config); err != nil {
		return nil, nil, fmt.Errorf("deposit wallet worker config: %w", err)
	}
	if err := config.Validate(); err != nil {
		return nil, nil, fmt.Errorf("deposit wallet worker config: %w", err)
	}
	var allocators []*walletallocation.ManagerAllocator
	for _, chain := range enabled {
		provider, ok := chain.(chains.DepositWalletAllocatorProvider)
		if !ok {
			return nil, nil, fmt.Errorf("enabled chain %s has no deposit wallet allocator provider", chain.Name())
		}
		provided, err := provider.DepositWalletAllocators()
		if err != nil {
			return nil, nil, fmt.Errorf("build %s deposit wallet allocators: %w", chain.Name(), err)
		}
		allocators = append(allocators, provided...)
	}

	registry, err := walletallocation.NewRegistry(allocators...)
	if err != nil {
		return nil, nil, fmt.Errorf("build deposit wallet allocator registry: %w", err)
	}
	expected := chains.EnabledBlockchainIDs(enabled)
	actual := registry.NetworkIDs()
	if !slices.Equal(expected, actual) {
		return nil, nil, fmt.Errorf("deposit wallet allocator networks %v do not match runtime-enabled networks %v", actual, expected)
	}
	capabilities := registry.AddressTypes()
	if !config.Enabled {
		// This flag controls local execution, not API admission. Keeping the
		// runtime capability snapshot available lets an API-only replica enqueue
		// work for a separate worker replica without changing request semantics.
		return nil, capabilities, nil
	}
	// Attach canonical history activation hooks (if chains contribute them)
	// so wallet allocation atomically freezes H and enqueues H-bounded history
	// jobs inside the same lease-fenced transaction. The composite routes by
	// network, so a canonical EVM hook cannot reject an unrelated Tron/Solana/
	// XRPL/Bitcoin allocation. NewSQLStore rejects a nil element, so the hook is
	// only appended when present.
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
	cycle := config.PollPeriod
	return &tasks.Task{
		Name: "deposit-wallet-allocation", Timeout: config.AttemptTimeout,
		CycleDelay: &cycle, Do: worker.ProcessNext,
	}, capabilities, nil
}

// collectActivationHook returns one network-routing wallet-allocation hook, or
// nil if no enabled chain contributes one. Each contributed chain owns every
// runtime network it reports. Multiple chains may contribute hooks, but two
// hooks claiming the same network are a fail-closed composition error.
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

// networkActivationHooks is the one hook accepted by walletallocation.SQLStore.
// Networks without a canonical hook deliberately no-op; their chain module
// retains responsibility for its own history handoff until its canonical slice
// is promoted.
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
