// Package chains turns each supported blockchain into a self-contained module.
//
// A Chain owns its own configuration schema (env tags live on a struct it
// returns from Config), its wiring (Init builds and initializes the wallet
// manager(s)), and — through the optional RouteProvider/TaskProvider interfaces
// — its HTTP routes and background tasks. The composition root (internal/app)
// only loops over All(), processes each chain's config, and probes those
// optional capabilities; it never names a concrete chain type.
//
// Adding a new chain is therefore a single new file plus one entry in All():
// nothing in app, the router or the task scheduler needs to change.
package chains

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"
)

// Deps carries the process-wide services a chain needs to wire itself up. It is
// passed to Init and stashed by the chain so the optional RouteProvider/
// TaskProvider methods can reuse it after construction.
type Deps struct {
	Context context.Context
	// Mode is the already-validated process mode from config.Config. Chains must
	// use this value for network composition instead of decoding MODE again.
	Mode      config.Mode
	Repos     *repositories.Repositories
	Scheduler gocron.Scheduler
	// DB is the raw gorm handle. A chain needs it to compose canonical runtime
	// components (durable leases, checkpoints, ledger) that operate below the
	// repository layer; Repos wraps the same connection for ordinary CRUD.
	DB *gorm.DB
	// Dynamic EVM profile catalogs are parsed once by the composition root and
	// shared with both runtime startup and the testnet control plane. The
	// admission timeout and network cap are the config package's constants;
	// the private-RPC switch is validated by config.Config before this
	// dependency set is built.
	DynamicEVMProfiles         *runtimeconfig.DynamicProfileCatalog
	DynamicEVMAdmissionTimeout time.Duration
	DynamicEVMMaxNetworks      int
	DynamicEVMAllowPrivateRPC  bool
}

// History-lane bounds shared by the families composed in this package.
const (
	// historyCheckpointMaximumAge is how stale the canonical checkpoint may be
	// when a wallet activates: its history job is bounded at that checkpoint,
	// and an old one would freeze a boundary nobody has verified recently.
	historyCheckpointMaximumAge = 10 * time.Minute
	// existingWalletEnrollmentLimit bounds how many pre-cutover deposit wallets
	// one history cycle enrolls, so a large existing address book converges
	// gradually instead of freezing the lane behind one huge pass.
	existingWalletEnrollmentLimit = 100

	// The UTXO ingester materialises Bitcoin's spendable coin set from
	// confirmed canonical transactions. It reads durable rows, never the node,
	// so it is cheap and its latency is bounded by confirmation depth rather
	// than by polling.
	bitcoinUTXOIngestPollInterval = 30 * time.Second
	bitcoinUTXOIngestTimeout      = 60 * time.Second
)

// Chain is one supported blockchain. Implementations are constructed zero-valued
// by All(); the orchestrator fills their config via Config()+envconfig before
// calling Init.
type Chain interface {
	// Name identifies the chain in logs and error messages.
	Name() string

	// Config returns a pointer to this chain's env-tagged config struct. The
	// orchestrator runs envconfig.Process on it before calling Init, so the
	// chain never imports the config-loading mechanism itself.
	Config() any

	// ApplyProcessMode injects the already-validated, process-wide mode before
	// any network-derived identity or endpoint is resolved. MODE deliberately
	// belongs to config.Config alone; chain-local config structs must not decode
	// it independently. Requiring this method on every Chain keeps that contract
	// compile-time visible for newly added modules, including disabled chains.
	ApplyProcessMode(config.Mode) error

	// BlockchainIDs returns the static, config-derived blockchain IDs this chain
	// manages (EVM reports both Ethereum and BSC). It is valid after Config has
	// been processed, even for a disabled chain, and feeds the cross-chain token
	// filter — so the set matches regardless of which chains are enabled.
	BlockchainIDs() []uuid.UUID

	// Init builds and initializes the chain's wallet manager(s) from the
	// processed config. It reports whether the chain is enabled (configured): a
	// disabled chain returns (false, nil) and is skipped for routes and tasks.
	// An error is returned only for a genuine wiring failure.
	Init(Deps) (enabled bool, err error)
}

// applyProcessMode is the shared fail-closed implementation used by every
// chain module. Init calls each module's public method again defensively so
// direct construction in tests and future non-App composition cannot retain a
// stale literal mode.
func applyProcessMode(target *config.Mode, mode config.Mode, chainName string) error {
	switch mode {
	case config.ModeTestnet, config.ModeMainnet:
		*target = mode
		return nil
	default:
		return fmt.Errorf(
			"%s process mode must be %q or %q, got %q",
			chainName,
			config.ModeTestnet,
			config.ModeMainnet,
			mode,
		)
	}
}

// RouteProvider is implemented by chains that mount HTTP routes. The router
// probes for it via a type assertion, so a chain without routes simply omits
// the method.
type RouteProvider interface {
	RegisterRoutes(*routes.Router)
}

// TaskProvider is implemented by chains that contribute background tasks. The
// scheduler probes for it via a type assertion, so a chain without tasks simply
// omits the method.
type TaskProvider interface {
	Tasks() []tasks.Task
}

// TaskSetValidator lets a chain enforce an exact task-ownership contract after
// task construction but before any job is registered with the scheduler. The
// canonical EVM runtime uses it to prove the complete 3*N+1 task set.
type TaskSetValidator interface {
	ValidateTasks([]tasks.Task) error
}

// RuntimeNetworkProvider is implemented by a chain whose initialized runtime
// network set differs from its static, config-derived catalog. Dynamic EVM is
// the primary example: only managers that initialized successfully may accept
// public API commands.
type RuntimeNetworkProvider interface {
	RuntimeBlockchainIDs() []uuid.UUID
}

// DepositWalletAllocatorProvider exposes one deterministic allocator for every
// runtime-enabled blockchain owned by a chain module. The composition root
// verifies this set exactly matches EnabledBlockchainIDs before starting the
// worker, so an enabled public network can never enqueue into a missing or
// ambiguous allocator.
type DepositWalletAllocatorProvider interface {
	DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error)
}

// Provisioner is implemented by a chain that must perform an explicit,
// context-bound startup transition after Init but before any money worker or
// deposit-wallet activation runs. The canonical EVM runtime uses it to verify
// node identity and freeze its authoritative H/H+1 checkpoint. The composition
// root calls Provision on every enabled chain that implements it; a chain
// without one simply omits the method. Provision must be idempotent.
type Provisioner interface {
	Provision(context.Context) error
}

// ActivationHookProvider is implemented by a chain that contributes an atomic
// wallet-allocation activation hook (the canonical history enqueuer freezes H
// and inserts H-bounded jobs inside the allocation transaction). The
// composition root injects the hook into the deposit-wallet allocation store.
// A provider returns nil when it has nothing to contribute (for example, the
// canonical runtime is disabled or not yet provisioned); the root treats a nil
// hook as "no contribution". The root scopes every contribution to the
// provider's runtime network IDs and rejects overlapping claims, allowing
// canonical hooks from multiple disjoint chain modules.
type ActivationHookProvider interface {
	ActivationHook() walletallocation.ActivationHook
}

// PublicAssetCapabilityProvider advertises only workflows that an initialized
// chain actually composed. The public API intersects this runtime snapshot with
// persisted chain_asset_states so either side can disable money admission.
type PublicAssetCapabilityProvider interface {
	PublicAssetCapabilities() []repositories.RuntimeAssetCapability
}

// newestActivatedAllowlistRevision reads the revision every runtime asset
// loader in this process would select for one network right now.
//
// The predicate is not this function's own: it is the one
// chainsync/runtimeassets.Load selects a snapshot with and
// chainsync/provisioning admission adopts (adoptWithinTransaction) — the
// newest revision already activated by the DATABASE clock. Reading it here with
// the app clock would let startup pin a revision no loader can see.
//
// Zero means the network has no activated revision at all, which is the state a
// fresh deployment provisions from rather than an error.
func newestActivatedAllowlistRevision(
	ctx context.Context, db *gorm.DB, blockchainID uuid.UUID,
) (int64, error) {
	if db == nil || blockchainID == uuid.Nil {
		return 0, errors.New("reading an allowlist revision requires a database and network")
	}
	var revision int64
	if err := db.WithContext(ctx).Raw(`
		SELECT COALESCE(max(revision), 0)
		  FROM asset_allowlist_revisions
		 WHERE blockchain_id = ? AND activated_at <= CURRENT_TIMESTAMP
	`, blockchainID).Scan(&revision).Error; err != nil {
		return 0, fmt.Errorf("read the activated allowlist revision for %s: %w", blockchainID, err)
	}
	return revision, nil
}

// pinAssetRevision reports the one immutable allowlist revision a chain may
// publish to the public API for a network, from the revision read before and
// after that chain composed its loaders.
//
// # Why a process publishes a revision at all
//
// Admitting an asset publishes a superseding revision and adopts it: every
// chain_asset_states row on the network moves to N+1 in the same transaction.
// A process that composed its decoders from N cannot see the new asset — not in
// live parsing, not in bounded history, and not in the outbound or consolidation
// selectors, which require an item's revision to equal the newest activated one.
// Enabling that asset while this process runs would therefore advertise a
// deposit address nothing here decodes and queue payouts nothing here claims.
// Publishing the pinned revision, and refusing any asset whose state has moved
// past it, is what makes enablement wait for a controlled restart instead.
//
// # Why two reads
//
// Every loader a chain composes — live, history, withdrawal, consolidation —
// selects between these two, so an unchanged pair proves they all pinned the
// revision returned. A changed pair means an admission activated mid-startup and
// this process is split across two revisions; there is no safe half to continue
// from, so composition refuses and the operator restarts into one of them.
//
// The single exception is a network that had NO activated revision when
// composition began: its own runtime seeds the first one, and an asset cannot be
// admitted onto a network that has no revision to supersede, so 0 -> N is this
// process's own seeding rather than a concurrent publisher.
func pinAssetRevision(chainName string, before, after int64) (int64, error) {
	if after <= 0 {
		return 0, fmt.Errorf(
			"%s composed a canonical runtime with no activated allowlist revision, so "+
				"it can publish no asset capability", chainName)
	}
	if before != 0 && before != after {
		return 0, fmt.Errorf(
			"%s composed its loaders across allowlist revisions %d and %d: an asset "+
				"admission activated during startup, so some of this process's decoders "+
				"are pinned to %d and some to %d and the public API would advertise a "+
				"revision no single worker is on. Restart this process",
			chainName, before, after, before, after)
	}
	return after, nil
}

// CollectPublicAssetCapabilities validates ownership and overlap once while
// the router is composed. Deposit and sweep admission are additionally
// process-local: without an executable worker on THIS replica the capability
// fails closed, so an API-only host never advertises something nothing here can
// perform.
func CollectPublicAssetCapabilities(
	enabled []Chain,
	depositWorkerReady bool,
) ([]repositories.RuntimeAssetCapability, error) {
	var capabilities []repositories.RuntimeAssetCapability
	seen := make(map[string]struct{})
	for _, chain := range enabled {
		provider, ok := chain.(PublicAssetCapabilityProvider)
		if !ok {
			continue
		}
		owned := make(map[uuid.UUID]struct{})
		ids := chain.BlockchainIDs()
		if runtimeProvider, ok := chain.(RuntimeNetworkProvider); ok {
			ids = runtimeProvider.RuntimeBlockchainIDs()
		}
		for _, id := range ids {
			if id != uuid.Nil {
				owned[id] = struct{}{}
			}
		}
		for _, capability := range provider.PublicAssetCapabilities() {
			if _, ok := owned[capability.NetworkID]; !ok {
				return nil, fmt.Errorf(
					"%s public asset capability references unowned network %s",
					chain.Name(),
					capability.NetworkID,
				)
			}
			if !depositWorkerReady {
				capability.DepositEnabled = false
			}
			key := capability.NetworkID.String() + "\x00" + string(capability.Standard)
			if _, duplicate := seen[key]; duplicate {
				return nil, fmt.Errorf(
					"duplicate public asset capability for network %s standard %s",
					capability.NetworkID,
					capability.Standard,
				)
			}
			seen[key] = struct{}{}
			capabilities = append(capabilities, capability)
		}
	}
	return capabilities, nil
}

// EnabledBlockchainIDs returns the deterministic, de-duplicated network set
// actually backed by initialized chain managers. It intentionally accepts only
// the enabled chain slice retained by app.App after Init succeeds.
func EnabledBlockchainIDs(enabled []Chain) []uuid.UUID {
	unique := make(map[uuid.UUID]struct{})
	for _, chain := range enabled {
		ids := chain.BlockchainIDs()
		if provider, ok := chain.(RuntimeNetworkProvider); ok {
			ids = provider.RuntimeBlockchainIDs()
		}
		for _, id := range ids {
			if id != uuid.Nil {
				unique[id] = struct{}{}
			}
		}
	}

	ids := make([]uuid.UUID, 0, len(unique))
	for id := range unique {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	return ids
}

// DepositWalletAllocatorRegistry builds the one allocator registry a deployment
// derives deposit addresses from. Its AddressTypes() map is what the public API
// store admits POST /wallets against, so this function is the single source of
// that map: the composition root calls it to build the allocation worker, and a
// capability test calls it to obtain the same map rather than restating one.
//
// The two must not diverge. An address type the API admits but no allocator can
// derive is a wallet request that is accepted and then never fulfilled; one an
// allocator derives but the API rejects is a network no merchant can use at all.
//
// The network-set equality check is part of the contract rather than a
// nicety: an allocator for a network the runtime did not enable would allocate
// addresses on a chain nothing here scans.
func DepositWalletAllocatorRegistry(enabled []Chain) (*walletallocation.Registry, error) {
	var allocators []*walletallocation.ManagerAllocator
	for _, chain := range enabled {
		provider, ok := chain.(DepositWalletAllocatorProvider)
		if !ok {
			return nil, fmt.Errorf("enabled chain %s has no deposit wallet allocator provider", chain.Name())
		}
		provided, err := provider.DepositWalletAllocators()
		if err != nil {
			return nil, fmt.Errorf("build %s deposit wallet allocators: %w", chain.Name(), err)
		}
		allocators = append(allocators, provided...)
	}
	registry, err := walletallocation.NewRegistry(allocators...)
	if err != nil {
		return nil, fmt.Errorf("build deposit wallet allocator registry: %w", err)
	}
	expected := EnabledBlockchainIDs(enabled)
	actual := registry.NetworkIDs()
	if !slices.Equal(expected, actual) {
		return nil, fmt.Errorf(
			"deposit wallet allocator networks %v do not match runtime-enabled networks %v",
			actual, expected)
	}
	return registry, nil
}

// ConfiguredBlockchainIDs returns the deterministic network catalog used by
// cross-chain reference-data endpoints. It intentionally considers every
// configured module, not only modules enabled by custody credentials, so API
// filtering remains stable when a mnemonic is rotated or temporarily absent.
// ApplyProcessMode must have succeeded for every chain before this is called.
func ConfiguredBlockchainIDs(configured []Chain) []uuid.UUID {
	unique := make(map[uuid.UUID]struct{})
	for _, chain := range configured {
		for _, id := range chain.BlockchainIDs() {
			if id != uuid.Nil {
				unique[id] = struct{}{}
			}
		}
	}

	ids := make([]uuid.UUID, 0, len(unique))
	for id := range unique {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	return ids
}

// All returns one zero-valued instance of every supported chain, in the order
// they are wired and mounted. This is the single registration point: adding a
// chain means adding its constructor here.
func All() []Chain {
	return []Chain{
		&evmChain{},
		&tronChain{},
		&solanaChain{},
		&xrplChain{},
		&bitcoinChain{},
	}
}
