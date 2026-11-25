// Package chains composes each supported blockchain and its lanes.
package chains

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/applog"
	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/tokenmeta"
	"fiatless/internal/walletallocation"
)

type Deps struct {
	// Bounded to the chain's composition and cancelled once it returns: never keep it.
	Context context.Context
	// Mode is the validated process mode; chains must not decode MODE again.
	Mode                       config.Mode
	Repos                      *repositories.Repositories
	Scheduler                  gocron.Scheduler
	DB                         *gorm.DB
	DynamicEVMProfiles         *runtimeconfig.DynamicProfileCatalog
	DynamicEVMAdmissionTimeout time.Duration
	DynamicEVMMaxNetworks      int
}

const (
	historyCheckpointMaximumAge   = 10 * time.Minute
	existingWalletEnrollmentLimit = 100

	bitcoinUTXOIngestPollInterval = 30 * time.Second
	bitcoinUTXOIngestTimeout      = 60 * time.Second
)

type Chain interface {
	Name() string

	Config() any

	ApplyProcessMode(config.Mode) error

	// Static, config-derived IDs; must be valid even for a disabled chain.
	BlockchainIDs() []uuid.UUID

	Init(Deps) (enabled bool, err error)
}

// Init calls this again so a chain built directly (tests) cannot keep a stale mode.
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

// Bitcoin, Solana and XRPL money lanes stay off on mainnet until a release follows their testnet re-acceptance.
func refuseUnacceptedMainnetLane(setting, family, testnet string) error {
	prefix := strings.ToUpper(family)
	never := ""
	if family == "Bitcoin" {
		never = " (Bitcoin payouts never were)"
	}
	return fmt.Errorf(
		"%s=true is refused on mainnet: %s payouts and consolidation have not been accepted on %s "+
			"since September 2026%s. Unset %s_OUTBOUND_ENABLED and %s_SWEEP_ENABLED to run mainnet %s "+
			"deposit-only; a release lifts this refusal once that re-acceptance passes",
		setting, family, testnet, never, prefix, prefix, family)
}

type TaskProvider interface {
	Tasks() []tasks.Task
}

type TaskSetValidator interface {
	ValidateTasks([]tasks.Task) error
}

type RuntimeNetworkProvider interface {
	RuntimeBlockchainIDs() []uuid.UUID
}

type DepositWalletAllocatorProvider interface {
	DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error)
}

// Runs after Init and before any money worker or wallet activation; must be idempotent.
type Provisioner interface {
	Provision(context.Context) error
}

// Networks or lanes a chain left out of this process; the chain may still compose the rest.
type NetworkFailureReporter interface {
	NetworkFailures() []error
}

// A failure that leaves one network out, so readiness does not also name it as one nothing configured.
type NetworkLeftOut struct {
	Network uuid.UUID
	Err     error
}

func (e *NetworkLeftOut) Error() string { return e.Err.Error() }
func (e *NetworkLeftOut) Unwrap() error { return e.Err }

// Composed networks that run but credit less than they should; named on /readyz without failing it.
type CoverageGapReporter interface {
	CoverageGaps() []string
}

// Composed networks whose sweep lane was skipped, with why; named on /readyz money_lanes without failing it.
type SweepSkipReporter interface {
	SkippedSweeps() []string
}

// Composed networks halted by a treasury their seed does not derive; named on /readyz money_lanes without failing it.
type TreasuryHaltReporter interface {
	TreasuryHalts() []provisioning.TreasuryHalt
}

// A stored treasury this seed does not derive halts the network instead of leaving it out: the network keeps
// crediting the addresses it knows and issues none, pays nothing and sweeps nothing.
func treasuryHalt(
	ctx context.Context, db *gorm.DB, network string, blockchainID uuid.UUID, signer *provisioning.SignerBinding,
	seed seedSetting,
) (*provisioning.TreasuryHalt, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	halt, err := provisioning.TreasuryHaltFor(ctx, db, blockchainID, *signer)
	if halt != nil {
		halt.Network = network
		halt.Reason = fmt.Errorf("from %s: %w; recreate the api with the seed and passphrase that derive the stored "+
			"one; see docs/runbooks/mainnet-launch-checklist.md section 4", seed.settings(), halt.Reason)
		logHalt(halt)
	}
	return halt, err
}

func logHalt(halt *provisioning.TreasuryHalt) {
	applog.L().Error("treasury binding differs from this seed: the network credits only the addresses it knows and "+
		"issues none, pays nothing and sweeps nothing", "network", halt.Network, "bound", halt.Bound,
		"derived", halt.Derived, "reason", halt.Reason)
}

func haltList(halt *provisioning.TreasuryHalt) []provisioning.TreasuryHalt {
	if halt == nil {
		return nil
	}
	return []provisioning.TreasuryHalt{*halt}
}

type ActivationHookProvider interface {
	ActivationHook() walletallocation.ActivationHook
}

// Advertise only workflows this process composed; the API intersects them with chain_asset_states.
type PublicAssetCapabilityProvider interface {
	PublicAssetCapabilities() []repositories.RuntimeAssetCapability
}

// A person's Sweep now on one network: the lane's own tick and gates, past the network's auto sweep switch.
type SweepSessionOpener interface {
	QueueSessionsNow(context.Context, uuid.UUID) error
}

// A lane that keeps its native minimum in its own setting, not a policy row (Bitcoin's), in the asset's units.
type SweepMinimumProvider interface {
	SweepMinimums() map[uuid.UUID]string
}

func CollectSweepMinimums(enabled []Chain) map[uuid.UUID]string {
	minimums := make(map[uuid.UUID]string)
	for _, chain := range enabled {
		if provider, ok := chain.(SweepMinimumProvider); ok {
			maps.Copy(minimums, provider.SweepMinimums())
		}
	}
	return minimums
}

// Return nil when the lane is off: the console reads absence as "lane disabled".
type SweepSessionOpenerProvider interface {
	SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener
}

type LiveRevisionProvider interface {
	LiveRevisions() map[uuid.UUID]func() int64
}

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

type TokenDescriberProvider interface {
	TokenDescribers() map[uuid.UUID]tokenmeta.Describer
}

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

// Database clock, as runtimeassets.Load uses: the app clock could pin a revision no loader sees.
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

// 0 -> N is this process seeding the first revision, not an admission during startup.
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

// The sets must be equal: an allocator for an unscanned network hands out addresses nothing watches.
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

func All() []Chain {
	return []Chain{
		&evmChain{},
		&tronChain{},
		&solanaChain{},
		&xrplChain{},
		&bitcoinChain{},
	}
}
