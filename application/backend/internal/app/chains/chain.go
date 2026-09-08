// Package chains turns each supported blockchain into a self-contained module.
// A Chain owns its configuration schema, its wiring and, through the optional
// provider interfaces, its routes and tasks; the composition root only loops
// over All() and probes those capabilities, never naming a concrete chain.
// Adding a chain is one new file plus one entry in All().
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
	"fiatless/internal/tokenmeta"
	"fiatless/internal/walletallocation"
)

// Deps carries the process-wide services a chain needs to wire itself up; it is
// passed to Init and stashed by the chain.
type Deps struct {
	Context context.Context
	// Mode is the validated process mode; chains must not decode MODE again.
	Mode      config.Mode
	Repos     *repositories.Repositories
	Scheduler gocron.Scheduler
	// DB is the raw gorm handle for canonical runtime components that operate
	// below the repository layer.
	DB *gorm.DB
	// Dynamic EVM profile catalogs are parsed once by the composition root and
	// shared with runtime startup and the testnet control plane.
	DynamicEVMProfiles         *runtimeconfig.DynamicProfileCatalog
	DynamicEVMAdmissionTimeout time.Duration
	DynamicEVMMaxNetworks      int
	DynamicEVMAllowPrivateRPC  bool
}

// History-lane bounds shared by the families composed in this package.
const (
	// historyCheckpointMaximumAge is how stale the canonical checkpoint may be
	// when a wallet activates; its history job is bounded at that checkpoint.
	historyCheckpointMaximumAge = 10 * time.Minute
	// existingWalletEnrollmentLimit bounds how many pre-cutover deposit wallets
	// one history cycle enrolls.
	existingWalletEnrollmentLimit = 100

	// The UTXO ingester materialises Bitcoin's spendable coin set from confirmed
	// canonical rows, never the node, so its latency is bounded by confirmation depth.
	bitcoinUTXOIngestPollInterval = 30 * time.Second
	bitcoinUTXOIngestTimeout      = 60 * time.Second
)

// Chain is one supported blockchain. Implementations are zero-valued by All();
// the orchestrator fills their config via Config()+envconfig before Init.
type Chain interface {
	// Name identifies the chain in logs and error messages.
	Name() string

	// Config returns a pointer to the env-tagged config struct; the orchestrator
	// runs envconfig.Process on it before Init.
	Config() any

	// ApplyProcessMode injects the validated process-wide mode before any
	// network-derived identity is resolved; chain configs must not decode MODE.
	ApplyProcessMode(config.Mode) error

	// BlockchainIDs returns the static, config-derived blockchain IDs this chain
	// manages, valid even for a disabled chain; it feeds the cross-chain token filter.
	BlockchainIDs() []uuid.UUID

	// Init builds the chain's wallet manager(s). A disabled chain returns
	// (false, nil); an error is a genuine wiring failure.
	Init(Deps) (enabled bool, err error)
}

// applyProcessMode is the shared fail-closed implementation; Init calls it
// again so direct construction in tests cannot retain a stale mode.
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

// RouteProvider is probed by type assertion; a chain without routes omits the method.
type RouteProvider interface {
	RegisterRoutes(*routes.Router)
}

// TaskProvider is probed by type assertion; a chain without tasks omits the method.
type TaskProvider interface {
	Tasks() []tasks.Task
}

// TaskSetValidator lets a chain enforce an exact task-ownership contract before
// any job is registered with the scheduler.
type TaskSetValidator interface {
	ValidateTasks([]tasks.Task) error
}

// RuntimeNetworkProvider is implemented by a chain whose initialized network
// set differs from its static catalog (dynamic EVM).
type RuntimeNetworkProvider interface {
	RuntimeBlockchainIDs() []uuid.UUID
}

// DepositWalletAllocatorProvider exposes one allocator per runtime-enabled
// blockchain; the composition root requires the set to equal EnabledBlockchainIDs.
type DepositWalletAllocatorProvider interface {
	DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error)
}

// Provisioner is an explicit, context-bound startup transition after Init and
// before any money worker or wallet activation runs (node identity, checkpoint
// freeze). Provision must be idempotent.
type Provisioner interface {
	Provision(context.Context) error
}

// ActivationHookProvider contributes an atomic wallet-allocation activation
// hook; nil means no contribution. The root scopes each hook to the provider's
// runtime network IDs and rejects overlapping claims.
type ActivationHookProvider interface {
	ActivationHook() walletallocation.ActivationHook
}

// PublicAssetCapabilityProvider advertises only workflows an initialized chain
// composed; the public API intersects this with chain_asset_states.
type PublicAssetCapabilityProvider interface {
	PublicAssetCapabilities() []repositories.RuntimeAssetCapability
}

// SweepSessionOpener is one consolidation lane's session tick: the method the
// scheduler already runs every poll interval. An operator's "sweep now" calls
// it and nothing else, so a console-opened session is the tick's own row with
// every one of its gates, never a second way to open one.
type SweepSessionOpener interface {
	QueueSessions(context.Context) error
}

// SweepSessionOpenerProvider is probed by type assertion; a chain whose
// consolidation lane is switched on returns that lane's tick under every
// network id it drives, and nil when the lane is off. Absence is what the
// console reads as "lane disabled": a session nobody will plan is a trap.
type SweepSessionOpenerProvider interface {
	SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener
}

// LiveRevisionProvider is probed by type assertion; a chain whose scanner
// adopts allowlist revisions in-process returns, per network it drives, a
// function answering the revision the scanner decodes with right now. The
// console's admission route waits on it to tell the operator whether the
// token is already decoded or a restart is still needed.
type LiveRevisionProvider interface {
	LiveRevisions() map[uuid.UUID]func() int64
}

// CollectLiveRevisions maps every network whose scanner can report its live
// allowlist revision to that reporter.
func CollectLiveRevisions(enabled []Chain) map[uuid.UUID]func() int64 {
	revisions := make(map[uuid.UUID]func() int64)
	for _, chain := range enabled {
		provider, ok := chain.(LiveRevisionProvider)
		if !ok {
			continue
		}
		for networkID, revision := range provider.LiveRevisions() {
			if networkID != uuid.Nil && revision != nil {
				revisions[networkID] = revision
			}
		}
	}
	return revisions
}

// CollectSweepSessionOpeners maps every network with a running consolidation
// lane in this process to that lane's tick.
func CollectSweepSessionOpeners(enabled []Chain) map[uuid.UUID]SweepSessionOpener {
	openers := make(map[uuid.UUID]SweepSessionOpener)
	for _, chain := range enabled {
		provider, ok := chain.(SweepSessionOpenerProvider)
		if !ok {
			continue
		}
		for networkID, opener := range provider.SweepSessionOpeners() {
			if networkID != uuid.Nil && opener != nil {
				openers[networkID] = opener
			}
		}
	}
	return openers
}

// TokenDescriberProvider is probed by type assertion; a chain whose node
// connection is dialled returns a tokenmeta.Describer under every network id
// it drives. Absence is what the console reads as "no describer": the route
// never admits a token nothing in this process can read.
type TokenDescriberProvider interface {
	TokenDescribers() map[uuid.UUID]tokenmeta.Describer
}

// CollectTokenDescribers maps every network a running runtime in this process
// can describe tokens for to that runtime's describer.
func CollectTokenDescribers(enabled []Chain) map[uuid.UUID]tokenmeta.Describer {
	describers := make(map[uuid.UUID]tokenmeta.Describer)
	for _, chain := range enabled {
		provider, ok := chain.(TokenDescriberProvider)
		if !ok {
			continue
		}
		for networkID, describer := range provider.TokenDescribers() {
			if networkID != uuid.Nil && describer != nil {
				describers[networkID] = describer
			}
		}
	}
	return describers
}

// newestActivatedAllowlistRevision reads the revision every runtime asset
// loader would select for one network right now, by the DATABASE clock as
// chainsync/runtimeassets.Load does; the app clock could pin a revision no
// loader can see. Zero means the network has no activated revision yet.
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

// pinAssetRevision reports the one allowlist revision a chain may publish for a
// network, from the revision read before and after it composed its loaders.
// Admitting an asset publishes a superseding revision, and decoders composed
// from the old one cannot see it, so publishing the pinned revision (and
// refusing any asset whose state moved past it) makes enablement wait for a
// restart. An unchanged pair proves every loader pinned the same revision; a
// changed pair means an admission activated mid-startup and the process is
// split, so it refuses. 0 -> N is this process's own seeding, not a publisher.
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

// CollectPublicAssetCapabilities validates ownership and overlap once while the
// router is composed. Deposit admission is process-local: without a deposit
// worker on this replica the capability fails closed.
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
// backed by initialized chain managers.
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
// derives deposit addresses from; its AddressTypes() map is what POST /wallets
// admits. An allocator for a network the runtime did not enable would allocate
// addresses on a chain nothing here scans, so the network sets must be equal.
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

// ConfiguredBlockchainIDs is the network catalog for cross-chain reference-data
// endpoints. It considers every configured module, not only those enabled by
// custody credentials, so API filtering stays stable when a mnemonic is absent.
// ApplyProcessMode must have succeeded for every chain first.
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

// All returns one zero-valued instance of every supported chain, in wiring
// order; adding a chain means adding its constructor here.
func All() []Chain {
	return []Chain{
		&evmChain{},
		&tronChain{},
		&solanaChain{},
		&xrplChain{},
		&bitcoinChain{},
	}
}
