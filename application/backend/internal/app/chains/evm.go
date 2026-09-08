package chains

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/applog"
	"fiatless/internal/chainsync/evm/provisioning"
	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	ethereum_routes "fiatless/internal/routes/ethereum"
	"fiatless/internal/tasks"
	"fiatless/internal/tokenmeta"
	evmtokenmeta "fiatless/internal/tokenmeta/evm"
	"fiatless/internal/walletallocation"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/pkg/blockchains/ethereum"
	eth_client "fiatless/pkg/blockchains/ethereum/utils/client"
	eth_wallet "fiatless/pkg/blockchains/ethereum/utils/wallet"
	"fiatless/pkg/httpclient"
	"fiatless/pkg/registry"
	"fiatless/pkg/services/etherscan"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

// evmConfig holds every EVM-compatible chain's settings. Ethereum, BSC and the
// database-configured dynamic networks share one chain-ID-keyed registry.
type evmConfig struct {
	// Mode is injected by Init from the process config; it has no env tag.
	Mode config.Mode

	EthereumMnemonic   string  `env:"ETHEREUM_WALLET_MNEMONIC"`
	EthereumPassphrase string  `env:"ETHEREUM_WALLET_PASSPHRASE"`
	EthereumNodeUrl    string  `env:"ETHEREUM_NODE_URL"`
	EthereumRPS        float64 `env:"ETHEREUM_RPS, default=10"`
	EtherscanAPIKey    string  `env:"ETHERSCAN_API_KEY"`

	BSCMnemonic   string  `env:"BSC_WALLET_MNEMONIC"`
	BSCPassphrase string  `env:"BSC_WALLET_PASSPHRASE"`
	BSCNodeUrl    string  `env:"BSC_NODE_URL"`
	BSCRPS        float64 `env:"BSC_RPS, default=10"`

	// Etherscan V2 settings for the bounded history lane and the terminal-watermark
	// verifier. The indexer only discovers transaction identities; the node
	// supplies every value that reaches the ledger. A dynamic chain overrides
	// these by naming an indexer_profile in blockchains.meta, resolved against
	// EVM_DYNAMIC_INDEXER_PROFILES_JSON.
	EtherscanBaseURL string  `env:"ETHERSCAN_BASE_URL, default=https://api.etherscan.io/v2/api"`
	EtherscanRPS     float64 `env:"ETHERSCAN_RPS, default=2"`

	// The canonical runtime is the only ingestion path; turning it off leaves a
	// configured EVM network with no ingestion, which requireCanonicalEVM refuses.
	// Starting it requires pre-provisioned identity, confirmation policy and asset
	// rows per network, and an explicit terminal-watermark verifier.
	CanonicalEnabled          bool   `env:"EVM_CANONICAL_ENABLED, default=true"`
	CanonicalTerminalVerifier string `env:"EVM_CANONICAL_TERMINAL_VERIFIER"`
	// CanonicalRuntime holds the runtime/history/scheduling knobs. Zero values
	// take the resolvers' defaults; explicit invalid values fail startup.
	CanonicalRuntime evmruntime.Config
	// CanonicalConfirmations seeds the confirmation policy on testnet auto-provisioning.
	CanonicalConfirmations int64 `env:"EVM_CANONICAL_CONFIRMATIONS, default=12"`

	// Outbound is off by default; enabling it requires a fee/cap policy for
	// every admitted runtime network.
	Outbound evmOutboundConfig

	// Sweep is off by default; Provision composes the lane.
	Sweep evmSweepConfig
}

// evmIndexerMeta is a dynamic EVM chain's resolved history indexer, filled by
// validateDynamicEVMMetaV1 from the EVM_DYNAMIC_INDEXER_PROFILES_JSON entry the
// row's indexer_profile names. APIKeyEnv is the NAME of the env var holding the
// key, never the key.
type evmIndexerMeta struct {
	Enabled       bool
	Provider      string
	BaseURL       string
	APIKeyEnv     string
	Confirmations int64
	RPS           float64
	AllowPrivate  bool
}

type evmChain struct {
	cfg      evmConfig
	registry *registry.Registry
	deps     Deps

	// builtinChainIDs marks the config-wired chains (Ethereum/BSC), which use
	// the global Etherscan settings.
	builtinChainIDs map[int64]bool
	// dynamicIndexer is the resolved indexer profile per dynamic chain id.
	dynamicIndexer map[int64]evmIndexerMeta
	dynamicRuntime map[int64]dynamicEVMRuntime
	// dynamicSweepResolver is the sweep signer a dynamic network composed while
	// its resolved secret was in scope; the mnemonic itself is never retained.
	dynamicSweepResolver map[int64]*registryEVMSweepSourceSignerResolver

	// canonicalRPC is the raw JSON-RPC client per chain id; the canonical runtime
	// needs the chainevm.RPC capability the manager's wrapped client hides.
	canonicalRPC map[int64]*eth_client.EthereumClient
	// bundle is the composed canonical runtime, non-nil only after a successful
	// Provision; until then the chain schedules nothing.
	bundle *evmruntime.Bundle
	// withdrawalWorker is built during Provision; nil unless outbound is enabled.
	withdrawalWorker *evmoutbound.Worker
	// sweepWorker is built during Provision; nil unless EVM_SWEEP_ENABLED.
	sweepWorker *evmsweep.SweepWorker
	// sweepNetworkIDs is the set of networks the sweep worker actually took, not
	// the bundle's set: buildSweepWorker skips a network it cannot compose a lane
	// for, and the published capability must not advertise those.
	sweepNetworkIDs map[uuid.UUID]struct{}

	// sweepAssetKeys are the asset keys EVM_SWEEP_POLICIES_JSON names per
	// network; the published sweep capability is ANDed with membership.
	sweepAssetKeys map[uuid.UUID][]string
	// assetRevisions is the allowlist revision every decoder this process
	// composed is pinned to, per network; see pinAssetRevision.
	assetRevisions map[uuid.UUID]int64
}

func (c *evmChain) Name() string { return "EVM (Ethereum/BSC)" }

func (c *evmChain) Config() any { return &c.cfg }

func (c *evmChain) ApplyProcessMode(mode config.Mode) error {
	return applyProcessMode(&c.cfg.Mode, mode, c.Name())
}

func (c *evmChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{
		constants.GetEthereumBlockchainID(c.ethNetwork()),
		constants.GetBSCBlockchainID(c.bscNetwork()),
	}
}

// RuntimeBlockchainIDs reports the EVM networks with an initialized manager,
// dynamic ones included and unconfigured built-ins excluded.
func (c *evmChain) RuntimeBlockchainIDs() []uuid.UUID {
	if c.registry == nil {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(c.registry.GetEVMManagers()))
	for _, manager := range c.registry.GetEVMManagers() {
		if manager != nil && manager.GetBlockchainID() != uuid.Nil {
			ids = append(ids, manager.GetBlockchainID())
		}
	}
	return ids
}

type reservedEVMWalletManager interface {
	CreateWalletWithID(context.Context, uuid.UUID) (*eth_wallet.EthereumWallet, error)
}

func (c *evmChain) DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error) {
	managers := c.registry.GetEVMManagers()
	allocators := make([]*walletallocation.ManagerAllocator, 0, len(managers))
	for _, manager := range managers {
		reserved, ok := manager.(reservedEVMWalletManager)
		if !ok {
			return nil, fmt.Errorf("EVM manager for blockchain %s does not support reserved wallet ids", manager.GetBlockchainID())
		}
		networkID := manager.GetBlockchainID()
		allocator, err := walletallocation.NewManagerAllocator(
			networkID,
			"evm_hex",
			func(ctx context.Context, id uuid.UUID) (string, error) {
				wallet, err := reserved.CreateWalletWithID(ctx, id)
				if err != nil {
					return "", err
				}
				return wallet.GetAddress().String(), nil
			},
		)
		if err != nil {
			return nil, err
		}
		allocators = append(allocators, allocator)
	}
	return allocators, nil
}

// Init wires Ethereum, BSC and the database-driven dynamic chains into a single
// registry. The chain is enabled when at least one manager ends up registered.
func (c *evmChain) Init(d Deps) (bool, error) {
	if err := c.ApplyProcessMode(d.Mode); err != nil {
		return false, err
	}
	// Parsed here so a malformed policy set fails startup before any wallet
	// manager exists; Provision composes the lane.
	_, sweepEnabled, err := c.cfg.Sweep.resolve()
	if err != nil {
		return false, fmt.Errorf("resolve EVM sweep configuration: %w", err)
	}
	if sweepEnabled && !c.cfg.CanonicalEnabled {
		// With canonical off the lane would start, claim nothing and report success.
		return false, errors.New(
			"EVM_SWEEP_ENABLED=true requires EVM_CANONICAL_ENABLED=true: the sweep lane " +
				"observes confirmed balances and settles against canonical ingestion",
		)
	}
	if err := refuseMainnetEVMConsolidation(sweepEnabled, c.cfg.Mode); err != nil {
		return false, err
	}
	c.deps = d
	c.registry = registry.NewRegistry()
	c.builtinChainIDs = make(map[int64]bool)
	c.dynamicIndexer = make(map[int64]evmIndexerMeta)
	c.dynamicSweepResolver = make(map[int64]*registryEVMSweepSourceSignerResolver)
	c.dynamicRuntime = make(map[int64]dynamicEVMRuntime)
	c.canonicalRPC = make(map[int64]*eth_client.EthereumClient)

	// Refused before any wallet manager can create custody metadata; re-checked
	// after the dynamic rows load.
	hasConfiguredBuiltins := c.cfg.EthereumMnemonic != "" || c.cfg.BSCMnemonic != ""
	if err := requireCanonicalEVM(c.cfg.CanonicalEnabled, hasConfiguredBuiltins); err != nil {
		return false, err
	}

	if c.cfg.EthereumMnemonic != "" {
		if err := c.addEthereum(d); err != nil {
			return false, err
		}
	}
	if c.cfg.BSCMnemonic != "" {
		if err := c.addBSC(d); err != nil {
			return false, err
		}
	}
	if err := c.addDynamic(d); err != nil {
		return false, err
	}
	if err := requireCanonicalEVM(c.cfg.CanonicalEnabled, c.registry.HasEVMManagers()); err != nil {
		return false, err
	}

	return c.registry.HasEVMManagers(), nil
}

// requireCanonicalEVM is EVM's arm of requireCanonical: EVM networks are
// optional, so a process composing none is not refused for a chain it never runs.
func requireCanonicalEVM(canonicalEnabled, hasNetworks bool) error {
	if !hasNetworks {
		return nil
	}
	return requireCanonical("EVM", canonicalEnabled, "EVM_CANONICAL_ENABLED")
}

// refuseMainnetEVMConsolidation keeps the consolidation lane off mainnet until
// G3 (docs/V1-DEFINITION-OF-DONE.md) proves it through real composition, which
// drops the signer and SLIP-44 data buildSweepWorker derives from. The message
// names EVM_OUTBOUND_ENABLED too because refuseMainnetEVMOutboundWithoutSweep's
// remedy would otherwise point back here.
func refuseMainnetEVMConsolidation(sweepEnabled bool, mode config.Mode) error {
	if !sweepEnabled || mode != config.ModeMainnet {
		return nil
	}
	return errors.New(
		"EVM_SWEEP_ENABLED=true is refused on mainnet: the consolidation lane cannot " +
			"meet acceptance — real dynamic-EVM composition drops the signer data the " +
			"lane derives from. G3 in docs/V1-DEFINITION-OF-DONE.md removes this refusal once its " +
			"acceptance fixtures pass through real composition; until then run mainnet " +
			"EVM deposit-only: unset EVM_SWEEP_ENABLED, and EVM_OUTBOUND_ENABLED with " +
			"it, because mainnet outbound is refused without a consolidation lane")
}

func (c *evmChain) RegisterRoutes(router *routes.Router) {
	// No chain-specific create-wallet route: a wallets row without
	// deposit_wallets and deposit_wallet_requested_assets rows is never credited
	// by canonical ownership. Addresses come from the allocation lane only.
	ethereum_routes.NewHandler(c.registry, c.deps.Repos, c.deps.Scheduler).Register(router)
}

func (c *evmChain) Tasks() []tasks.Task {
	// The bundle is non-nil only after a successful Provision, so a mis-sequenced
	// startup schedules nothing rather than half its ingestion.
	if c.bundle == nil {
		return nil
	}
	out := c.bundle.Tasks()
	if c.withdrawalWorker != nil {
		out = append(out, c.withdrawalTasks()...)
	}
	if c.sweepWorker != nil {
		out = append(out, c.sweepWorker.Tasks(c.sweepTaskConfig())...)
	}
	return out
}

// ValidateTasks proves the runtime owns one live, confirmation and watchdog task
// per provisioned network plus one global history task, before any job is registered.
func (c *evmChain) ValidateTasks(provided []tasks.Task) error {
	if !c.cfg.CanonicalEnabled {
		return nil
	}
	if c.bundle == nil || !c.bundle.Ready() {
		return errors.New("canonical EVM runtime is not provisioned")
	}
	var sweepTasks []string
	if c.sweepWorker != nil {
		sweepTasks = c.sweepWorker.TaskNames(c.sweepTaskConfig())
	}
	return validateCanonicalEVMTasks(
		c.bundle.NetworkIDs(), c.withdrawalWorker != nil, sweepTasks, provided)
}

func validateCanonicalEVMTasks(
	networkIDs []uuid.UUID, outbound bool, sweepTasks []string, provided []tasks.Task,
) error {
	expected := make(map[string]struct{}, len(networkIDs)*3+12)
	for _, networkID := range networkIDs {
		expected["canonical-evm-live-"+networkID.String()] = struct{}{}
		expected["canonical-evm-confirmation-"+networkID.String()] = struct{}{}
		expected["canonical-evm-watchdog-"+networkID.String()] = struct{}{}
	}
	expected["canonical-evm-history-backfill"] = struct{}{}
	if outbound {
		expected["canonical-evm-withdrawal-broadcast"] = struct{}{}
		expected["canonical-evm-withdrawal-settlement"] = struct{}{}
		expected["canonical-evm-withdrawal-recovery"] = struct{}{}
		expected["canonical-evm-withdrawal-reconciliation"] = struct{}{}
	}
	// The lane names its own loops; restating them here is how one goes missing.
	for _, name := range sweepTasks {
		expected[name] = struct{}{}
	}
	if len(provided) != len(expected) {
		return fmt.Errorf("canonical EVM task coverage = %d, want %d", len(provided), len(expected))
	}
	seen := make(map[string]struct{}, len(provided))
	for _, task := range provided {
		if _, ok := expected[task.Name]; !ok {
			return fmt.Errorf("unexpected canonical EVM task %q", task.Name)
		}
		if _, duplicate := seen[task.Name]; duplicate {
			return fmt.Errorf("duplicate canonical EVM task %q", task.Name)
		}
		seen[task.Name] = struct{}{}
	}
	return nil
}

// Provision composes and provisions the canonical EVM runtime. It runs after
// Init (every manager and raw RPC client exists) and before any task starts.
// It is fail-closed: missing provisioning rows or a misrouted endpoint return
// an error and leave the chain on no tasks rather than partially live.
func (c *evmChain) Provision(ctx context.Context) error {
	if !c.cfg.CanonicalEnabled {
		// The gate is requireCanonicalEVM in Init, scoped to configured networks;
		// repeating it here would refuse an EVM chain with no networks at all.
		return nil
	}
	networks, err := c.canonicalNetworks()
	if err != nil {
		return err
	}
	// Read before the first loader composes: every lane selects its assets
	// between this read and the one at the end of Provision. The seeder only
	// creates revision 1 where none exists, so it never moves the window.
	revisionsBefore, err := evmAllowlistRevisions(ctx, c.deps.DB, networks)
	if err != nil {
		return err
	}
	// Testnet auto-seeds the per-network canonical rows. Mainnet requires an
	// explicit, audited operator provisioning step.
	if c.cfg.Mode != config.ModeMainnet {
		if err := provisioning.SeedEVMCanonical(ctx, c.deps.DB, c.canonicalSeedNetworks(), c.cfg.CanonicalRuntime.Owner); err != nil {
			return fmt.Errorf("seed canonical EVM config: %w", err)
		}
	}
	if err := c.validateDynamicNativeDecimals(ctx); err != nil {
		return fmt.Errorf("validate dynamic EVM native decimals: %w", err)
	}
	bundle, err := evmruntime.NewBundle(ctx, c.deps.DB, networks, c.cfg.CanonicalRuntime)
	if err != nil {
		return fmt.Errorf("compose canonical EVM runtime: %w", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		return fmt.Errorf("provision canonical EVM runtime: %w", err)
	}

	chainIDs := make([]int64, 0, len(c.registry.GetEVMManagers()))
	for chainID := range c.registry.GetEVMManagers() {
		chainIDs = append(chainIDs, chainID)
	}
	policies, outboundEnabled, err := c.cfg.Outbound.resolve(chainIDs)
	if err != nil {
		return fmt.Errorf("resolve canonical EVM outbound policy: %w", err)
	}
	sweepWorker, sweepNetworkIDs, err := resolveEVMSweepWorker(c.buildSweepWorker(ctx, policies))
	if err != nil {
		return err
	}
	// Withdrawals spend only the treasury and deposits land on per-index
	// addresses, so mainnet outbound without a consolidation lane strands every
	// payout. Deposit-only mainnet is allowed.
	if err := refuseMainnetEVMOutboundWithoutSweep(
		outboundEnabled, sweepWorker != nil, c.cfg.Mode); err != nil {
		return err
	}
	var withdrawalWorker *evmoutbound.Worker
	if outboundEnabled {
		worker, workerErr := c.buildWithdrawalWorker(policies)
		if workerErr != nil {
			return fmt.Errorf("compose canonical EVM withdrawal worker: %w", workerErr)
		}
		withdrawalWorker = worker
	}
	revisionsAfter, err := evmAllowlistRevisions(ctx, c.deps.DB, networks)
	if err != nil {
		return err
	}
	pinned := make(map[uuid.UUID]int64, len(revisionsAfter))
	for networkID, after := range revisionsAfter {
		revision, err := pinAssetRevision(
			"EVM network "+networkID.String(), revisionsBefore[networkID], after)
		if err != nil {
			return err
		}
		pinned[networkID] = revision
	}

	c.bundle = bundle
	c.withdrawalWorker = withdrawalWorker
	c.sweepWorker = sweepWorker
	c.sweepNetworkIDs = sweepNetworkIDs
	c.assetRevisions = pinned

	applog.L().Info("canonical EVM runtime provisioned", "networks", len(networks))
	return nil
}

// evmAllowlistRevisions reads the activated allowlist revision of every
// canonical network this process is composing.
func evmAllowlistRevisions(
	ctx context.Context, db *gorm.DB, networks []evmruntime.Network,
) (map[uuid.UUID]int64, error) {
	revisions := make(map[uuid.UUID]int64, len(networks))
	for _, network := range networks {
		revision, err := newestActivatedAllowlistRevision(ctx, db, network.BlockchainID)
		if err != nil {
			return nil, err
		}
		revisions[network.BlockchainID] = revision
	}
	return revisions, nil
}

// refuseMainnetEVMOutboundWithoutSweep keeps mainnet withdrawals closed unless a
// consolidation lane is actually composed. The condition is the composed worker,
// not EVM_SWEEP_ENABLED: every reachability gate is checked while building the
// lane, and a flag without a lane is a treasury nothing refills.
func refuseMainnetEVMOutboundWithoutSweep(
	outboundEnabled, sweepComposed bool, mode config.Mode,
) error {
	if outboundEnabled && !sweepComposed && mode == config.ModeMainnet {
		return errors.New(
			"EVM_OUTBOUND_ENABLED=true is refused on mainnet without a composed sweep " +
				"lane: no consolidation refills the treasury withdrawals spend from, so " +
				"payouts fail as insufficient funds while deposits sit unspendable. Set " +
				"EVM_SWEEP_ENABLED=true with its policies, or run mainnet EVM deposit-only")
	}
	return nil
}

// evmSweepSignerRouter dispatches a source-signer request to the resolver of
// the network it names. Each network has its own mnemonic and coin type; another
// network's resolver could succeed with a key derived from the wrong mnemonic.
type evmSweepSignerRouter struct {
	resolvers map[uuid.UUID]evmsweep.SourceSignerResolver
}

func (evmSweepSignerRouter) String() string { return "evmSweepSignerRouter{redacted}" }

func (evmSweepSignerRouter) GoString() string { return "evmSweepSignerRouter{redacted}" }

func (evmSweepSignerRouter) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"evmSweepSignerRouter","redacted":true}`), nil
}

func (router evmSweepSignerRouter) ResolveSourceSigner(
	ctx context.Context,
	identity evmsweep.SourceSignerIdentity,
) (evmsweep.ResolvedSourceSigner, error) {
	resolver, ok := router.resolvers[identity.BlockchainID]
	if !ok {
		return evmsweep.ResolvedSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	return resolver.ResolveSourceSigner(ctx, identity)
}

// buildSweepWorker composes the EVM consolidation lane; (nil, nil, nil) when
// EVM_SWEEP_ENABLED is unset. The returned set is the networks the worker took,
// which is neither the configured set nor the bundle's: a network whose lane
// cannot compose is skipped, and the public capability must name the survivors.
func (c *evmChain) buildSweepWorker(
	ctx context.Context,
	feePolicies map[int64]evmoutbound.NetworkPolicy,
) (*evmsweep.SweepWorker, map[uuid.UUID]struct{}, error) {
	policies, enabled, err := c.cfg.Sweep.resolve()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve EVM sweep configuration: %w", err)
	}
	if !enabled {
		return nil, nil, nil
	}
	store, err := evmsweep.NewStore(c.deps.DB, policies)
	if err != nil {
		return nil, nil, err
	}

	managers := c.registry.GetEVMManagers()
	resolvers := make(map[uuid.UUID]evmsweep.SourceSignerResolver, len(managers))
	networks := make([]evmsweep.SweepWorkerNetwork, 0, len(managers))
	composed := make(map[uuid.UUID]struct{}, len(managers))
	// One misconfigured network must not suppress the others' lane; a skipped
	// chain is logged at ERROR. If nothing composes the worker is refused: a lane
	// with no networks reports success and consolidates nothing.
	skipped := make(map[int64]error, len(managers))
	skip := func(chainID int64, reason error) {
		skipped[chainID] = reason
		applog.L().Error("EVM sweep lane skipped a network",
			"chain_id", chainID, "reason", reason.Error())
	}
	for chainID, manager := range managers {
		blockchainID := manager.GetBlockchainID()
		node, ok := c.canonicalRPC[chainID]
		if !ok || node == nil {
			skip(chainID, fmt.Errorf("no raw node client"))
			continue
		}
		// The sweep planner prices its transfers with the outbound fee model.
		feePolicy, ok := feePolicies[chainID]
		if !ok {
			skip(chainID, errors.New(
				"no fee policy: sweeping prices its transfers with the outbound fee "+
					"model, so EVM_OUTBOUND_POLICIES_JSON must cover this chain"))
			continue
		}
		// A dynamic network composed its resolver during Init while its secret
		// was in scope; a built-in derives one here from the process config.
		resolver, ok := c.dynamicSweepResolver[chainID]
		if !ok {
			mnemonic, passphrase, coinType := c.sweepKeyMaterial(chainID)
			if mnemonic == "" {
				skip(chainID, errors.New("no configured signer mnemonic"))
				continue
			}
			built, err := newRegistryEVMSweepSourceSignerResolver(
				manager, wallet.NewBIP44KeyGenerator(mnemonic, passphrase), chainID, coinType,
			)
			if err != nil {
				skip(chainID, fmt.Errorf("compose sweep signer: %w", err))
				continue
			}
			resolver = built
		}
		resolvers[blockchainID] = resolver

		provider := c.canonicalProviderName(chainID)
		views, err := evmSweepPlanningViews(blockchainID, chainID, provider, node, feePolicy)
		if err != nil {
			skip(chainID, fmt.Errorf("compose sweep views: %w", err))
			continue
		}
		network, err := evmsweep.NewSweepWorkerNetwork(
			blockchainID, chainID, provider, node, views)
		if err != nil {
			skip(chainID, fmt.Errorf("compose sweep network: %w", err))
			continue
		}
		networks = append(networks, network)
		composed[blockchainID] = struct{}{}

		assetKeys := policies.EIP155AssetKeys(chainID)
		if err := c.admitOrAssertEVMSweepAssets(ctx, blockchainID, assetKeys); err != nil {
			return nil, nil, err
		}
		if c.sweepAssetKeys == nil {
			c.sweepAssetKeys = make(map[uuid.UUID][]string, 4)
		}
		c.sweepAssetKeys[blockchainID] = assetKeys
	}

	if len(networks) == 0 {
		// Carry every chain's own reason so an operator can act on it.
		chainIDs := make([]int64, 0, len(skipped))
		for chainID := range skipped {
			chainIDs = append(chainIDs, chainID)
		}
		sort.Slice(chainIDs, func(i, j int) bool { return chainIDs[i] < chainIDs[j] })
		reasons := make([]string, 0, len(chainIDs))
		for _, chainID := range chainIDs {
			reasons = append(reasons, fmt.Sprintf("chain %d: %s", chainID, skipped[chainID]))
		}
		return nil, nil, fmt.Errorf(
			"EVM sweeping is enabled but no network could compose its lane, so it "+
				"would consolidate nothing and report success: %s",
			strings.Join(reasons, "; "))
	}

	executions, err := evmsweep.NewExecutionStore(
		c.deps.DB, policies, evmSweepSignerRouter{resolvers: resolvers})
	if err != nil {
		return nil, nil, err
	}
	worker, err := evmsweep.NewSweepWorker(
		executions, store, c.sweepTaskConfig().WorkerConfig(), networks)
	if err != nil {
		return nil, nil, err
	}
	return worker, composed, nil
}

// sweepTaskConfig is the one place the lane's schedule is derived, so Tasks and
// the worker bounds cannot disagree.
func (c *evmChain) sweepTaskConfig() evmsweep.SweepTaskConfig {
	owner := c.cfg.CanonicalRuntime.Owner
	if owner == "" {
		owner = "fiatless-evm-sweep"
	}
	return evmsweep.SweepTaskConfig{
		Owner:            owner,
		LeaseDuration:    evmSweepLeaseDuration,
		PlanningPageSize: evmSweepPageSize,
		PollInterval:     c.cfg.Sweep.PollInterval,
	}
}

// sweepKeyMaterial returns a built-in chain's mnemonic, passphrase and BIP-44
// coin type. Dynamic networks compose their resolver during Init instead, so
// their resolved signer profile is never retained.
func (c *evmChain) sweepKeyMaterial(chainID int64) (string, string, uint32) {
	switch chainID {
	case getEVMChainID(models.EthereumMainnet), getEVMChainID(models.EthereumTestnetSepolia):
		return c.cfg.EthereumMnemonic, c.cfg.EthereumPassphrase, utils.EthereumCoinType
	case getBSCChainID(models.BSCMainnet), getBSCChainID(models.BSCTestnet):
		return c.cfg.BSCMnemonic, c.cfg.BSCPassphrase, utils.EthereumCoinType
	}
	return "", "", utils.EthereumCoinType
}

// evmSweepPlanningViews binds one node to the four read-only views the lane's
// front half needs; the split is by capability, so an observation path cannot
// reach a signing call.
func evmSweepPlanningViews(
	blockchainID uuid.UUID,
	chainID int64,
	provider string,
	node *eth_client.EthereumClient,
	feePolicy evmoutbound.NetworkPolicy,
) (evmsweep.SweepPlanningViews, error) {
	nativeObservation, err := evmsweep.NewNativeObservationNetwork(
		blockchainID, chainID, provider, node)
	if err != nil {
		return evmsweep.SweepPlanningViews{}, err
	}
	erc20Observation, err := evmsweep.NewERC20ObservationNetwork(
		blockchainID, chainID, provider, node)
	if err != nil {
		return evmsweep.SweepPlanningViews{}, err
	}
	nativePlanning, err := evmsweep.NewNativePlanningNetwork(
		blockchainID, chainID, provider, node, feePolicy,
		models.WithdrawalFeePolicyNormal)
	if err != nil {
		return evmsweep.SweepPlanningViews{}, err
	}
	erc20Planning, err := evmsweep.NewERC20PlanningNetwork(
		blockchainID, chainID, provider, node, feePolicy,
		models.WithdrawalFeePolicyNormal)
	if err != nil {
		return evmsweep.SweepPlanningViews{}, err
	}
	return evmsweep.SweepPlanningViews{
		NativeObservation: nativeObservation,
		ERC20Observation:  erc20Observation,
		NativePlanning:    nativePlanning,
		ERC20Planning:     erc20Planning,
	}, nil
}

// errEVMSweepAwaitingOperator is the one composition failure that does not stop
// the chain; see resolveEVMSweepWorker.
var errEVMSweepAwaitingOperator = errors.New(
	"EVM sweeping awaits an operator's asset admission")

// admitOrAssertEVMSweepAssets opens the chain_asset_states.sweep_enabled gate
// the lane's selectors read, or on mainnet proves an operator already opened it.
// Nothing else writes that column for this family, so without this the lane
// composes, reports healthy and consolidates nothing. Mainnet only asserts: an
// env var must never open a money path without the audited operator action
// (`fiatless enable-asset -sweep`).
func (c *evmChain) admitOrAssertEVMSweepAssets(
	ctx context.Context, blockchainID uuid.UUID, assetKeys []string,
) error {
	if c.cfg.Mode != config.ModeMainnet {
		if err := admitEVMSweepAssets(
			ctx, c.deps.DB, blockchainID, assetKeys); err != nil {
			return err
		}
		if err := assertEVMPolicyAssetsSweepable(
			c.deps.DB, blockchainID, assetKeys); err != nil {
			return err
		}
		return refuseUnpolicedSweepAssets(
			c.deps.DB, blockchainID, "EVM", "EVM_SWEEP_POLICIES_JSON", assetKeys)
	}
	if err := assertEVMPolicyAssetsSweepable(
		c.deps.DB, blockchainID, assetKeys); err != nil {
		return fmt.Errorf(
			"%w: %s. On mainnet EVM_SWEEP_ENABLED alone never opens a money path — "+
				"an operator must admit each asset:\n"+
				"  fiatless enable-asset -chain %s -asset <chain_asset_id> -sweep \\\n"+
				"    -operator <name> -verified-by <how> -reason <why>",
			errEVMSweepAwaitingOperator, err, blockchainID)
	}
	// Not wrapped in errEVMSweepAwaitingOperator: that sentinel downgrades to
	// no lane because a gate is not yet open; this is a gate opened wider than
	// the policy, and the remedy differs.
	return refuseUnpolicedSweepAssets(
		c.deps.DB, blockchainID, "EVM", "EVM_SWEEP_POLICIES_JSON", assetKeys)
}

// assertEVMPolicyAssetsSweepable requires every asset EVM_SWEEP_POLICIES_JSON
// names on this network to be active and sweep_enabled. A network-wide count
// would be satisfied by one unrelated admitted asset while the configured one
// has no admission the selectors can match.
func assertEVMPolicyAssetsSweepable(
	db *gorm.DB, blockchainID uuid.UUID, assetKeys []string,
) error {
	if len(assetKeys) == 0 {
		return fmt.Errorf(
			"EVM sweeping is enabled but EVM_SWEEP_POLICIES_JSON names no asset on %s, "+
				"so the lane would plan nothing on that network and report success",
			blockchainID)
	}
	var sweepable []struct {
		AssetKey string `gorm:"column:asset_key"`
	}
	if err := db.Raw(`
		SELECT asset.asset_key
		  FROM chain_assets AS asset
		  JOIN chain_asset_states AS asset_state
		    ON asset_state.chain_asset_id = asset.id
		   AND asset_state.blockchain_id = asset.blockchain_id
		 WHERE asset.blockchain_id = ?
		   AND asset.asset_key IN ?
		   AND asset_state.state = 'active'
		   AND asset_state.sweep_enabled
	`, blockchainID, assetKeys).Scan(&sweepable).Error; err != nil {
		return fmt.Errorf("count sweepable EVM assets on %s: %w", blockchainID, err)
	}
	admitted := make(map[string]struct{}, len(sweepable))
	for _, row := range sweepable {
		admitted[row.AssetKey] = struct{}{}
	}
	// assetKeys arrives sorted, so the refusal names the same asset on every replica.
	for _, assetKey := range assetKeys {
		if _, ok := admitted[assetKey]; !ok {
			return fmt.Errorf(
				"EVM sweep policy asset %q on %s is not an active asset with sweep_enabled, "+
					"so the lane would never plan it and would report success without "+
					"consolidating it. Provisioning sets this from EVM_SWEEP_ENABLED; an "+
					"asset never admitted, or quarantined after provisioning, lands here",
				assetKey, blockchainID)
		}
	}
	return nil
}

// resolveEVMSweepWorker decides what a sweep-composition failure costs. A
// misconfiguration of this process stops the chain. The missing operator
// admission is downgraded to no lane plus a loud log, because aborting would
// take deposit ingestion down for a capability one command switches on.
func resolveEVMSweepWorker(
	worker *evmsweep.SweepWorker, networkIDs map[uuid.UUID]struct{}, err error,
) (*evmsweep.SweepWorker, map[uuid.UUID]struct{}, error) {
	if errors.Is(err, errEVMSweepAwaitingOperator) {
		applog.L().Error("EVM sweep lane not composed", "error", err)
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("compose canonical EVM sweep worker: %w", err)
	}
	return worker, networkIDs, nil
}

// admitEVMSweepAssets turns EVM_SWEEP_ENABLED into the database admission the
// selectors read, restricted to the assets the policy names and to active ones
// (the capability CHECK refuses the flag on any other state).
func admitEVMSweepAssets(
	ctx context.Context, db *gorm.DB, blockchainID uuid.UUID, assetKeys []string,
) error {
	if len(assetKeys) == 0 {
		return nil
	}
	if err := db.WithContext(ctx).Exec(`
		UPDATE chain_asset_states AS asset_state
		   SET sweep_enabled = TRUE, updated_at = clock_timestamp()
		  FROM chain_assets AS asset
		 WHERE asset.id = asset_state.chain_asset_id
		   AND asset.blockchain_id = asset_state.blockchain_id
		   AND asset_state.blockchain_id = ?
		   AND asset.asset_key IN ?
		   AND asset_state.state = 'active'
		   AND NOT asset_state.sweep_enabled
	`, blockchainID, assetKeys).Error; err != nil {
		return fmt.Errorf("admit EVM sweep assets on %s: %w", blockchainID, err)
	}
	return nil
}

// buildWithdrawalWorker binds each initialized EVM manager's node client and
// treasury signer to the durable outbound state machine.
func (c *evmChain) buildWithdrawalWorker(policies map[int64]evmoutbound.NetworkPolicy) (*evmoutbound.Worker, error) {
	store, err := evmoutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, err
	}
	networks := make(map[uuid.UUID]evmoutbound.Network)
	for chainID, manager := range c.registry.GetEVMManagers() {
		node, ok := c.canonicalRPC[chainID]
		if !ok || node == nil {
			return nil, fmt.Errorf("canonical EVM chain %d has no raw node client", chainID)
		}
		mainWallet, err := manager.GetMainWallet()
		if err != nil {
			return nil, fmt.Errorf("canonical EVM chain %d treasury signer: %w", chainID, err)
		}
		networks[manager.GetBlockchainID()] = evmoutbound.Network{
			Provider: c.canonicalProviderName(chainID),
			Node:     node,
			Signer:   mainWallet,
			Policy:   policies[chainID],
		}
	}
	owner := c.cfg.CanonicalRuntime.Owner
	if owner == "" {
		owner = "fiatless-evm-outbound"
	}
	return evmoutbound.NewWorkerWithConfig(store, evmoutbound.WorkerConfig{
		Owner: owner, LeaseDuration: evmOutboundLeaseDuration,
		ObservationTimeout: evmOutboundObservationTimeout,
		BroadcastTimeout:   evmOutboundBroadcastTimeout,
		RetryDelay:         evmOutboundRetryDelay,
	}, networks)
}

// withdrawalTasks are the four recurring outbound jobs; the two that touch a
// node run at the faster pace.
func (c *evmChain) withdrawalTasks() []tasks.Task {
	slow, fast := tasks.Pace(c.cfg.Outbound.PollInterval)
	broadcast, reconciliation := fast, fast
	settlement, recovery := slow, slow
	broadcastTimeout := evmOutboundLeaseDuration + evmOutboundBroadcastTimeout + 10*time.Second
	return []tasks.Task{
		{Name: "canonical-evm-withdrawal-broadcast", Timeout: broadcastTimeout, CycleDelay: &broadcast, Do: c.withdrawalWorker.ProcessNext},
		{Name: "canonical-evm-withdrawal-settlement", Timeout: time.Minute, CycleDelay: &settlement, Do: c.withdrawalWorker.SettleNext},
		{Name: "canonical-evm-withdrawal-recovery", Timeout: time.Minute, CycleDelay: &recovery, Do: c.withdrawalWorker.RecoverExpired},
		{Name: "canonical-evm-withdrawal-reconciliation", Timeout: broadcastTimeout, CycleDelay: &reconciliation, Do: c.withdrawalWorker.ReconcileNext},
	}
}

// ActivationHook is attached to the deposit-wallet allocation transaction by
// the composition root; nil unless the canonical runtime is provisioned.
func (c *evmChain) ActivationHook() walletallocation.ActivationHook {
	if c.bundle == nil {
		return nil
	}
	return c.bundle.ActivationHook()
}

// PublicAssetCapabilities reports the workflows the provisioned runtime backs,
// per network: buildSweepWorker skips a network whose lane cannot compose, so a
// chain-wide answer would advertise consolidation for exactly the networks the
// selectors never see. The allowlist revision is per network for the same reason.
func (c *evmChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil || !c.bundle.Ready() {
		return nil
	}
	networkIDs := c.bundle.NetworkIDs()
	live := c.bundle.LiveRevisions()
	capabilities := make([]repositories.RuntimeAssetCapability, 0, len(networkIDs)*2)
	for _, networkID := range networkIDs {
		_, sweeping := c.sweepNetworkIDs[networkID]
		for _, standard := range []models.AssetStandard{
			models.AssetStandardNative,
			models.AssetStandardEVMERC20,
		} {
			capabilities = append(capabilities, repositories.RuntimeAssetCapability{
				NetworkID:         networkID,
				Standard:          standard,
				AllowlistRevision: c.assetRevisions[networkID],
				// The scanner adopts console admissions in-process; the public
				// API must follow it or every asset on the network goes dark
				// until a restart the operator was told is no longer needed.
				LiveRevision:      live[networkID],
				DepositEnabled:    true,
				WithdrawalEnabled: c.withdrawalWorker != nil,
				SweepEnabled:      c.sweepWorker != nil && sweeping,
				SweepAssetKeys:    c.sweepAssetKeys[networkID],
			})
		}
	}
	return capabilities
}

// canonicalNetworks assembles one runtime.Network per initialized EVM manager;
// it fails closed if any dependency is missing.
func (c *evmChain) canonicalNetworks() ([]evmruntime.Network, error) {
	managers := c.registry.GetEVMManagers()
	networks := make([]evmruntime.Network, 0, len(managers))
	for chainID, manager := range managers {
		node, ok := c.canonicalRPC[chainID]
		if !ok || node == nil {
			return nil, fmt.Errorf("canonical EVM chain %d has no raw node client", chainID)
		}
		history, err := c.canonicalEtherscanClient(chainID)
		if err != nil {
			return nil, err
		}
		verifier, err := selectCanonicalTerminalVerifier(
			c.cfg.CanonicalTerminalVerifier, history, c.cfg.Mode)
		if err != nil {
			return nil, fmt.Errorf("canonical EVM chain %d: %w", chainID, err)
		}
		networks = append(networks, evmruntime.Network{
			BlockchainID:     manager.GetBlockchainID(),
			ChainID:          chainID,
			NodeProvider:     c.canonicalProviderName(chainID),
			Node:             node,
			History:          history,
			TerminalVerifier: verifier,
		})
	}
	if len(networks) == 0 {
		return nil, errors.New("canonical EVM mode is enabled but no EVM network is configured")
	}
	return networks, nil
}

// canonicalSeedNetworks maps the initialized managers to the testnet seeder input.
func (c *evmChain) canonicalSeedNetworks() []provisioning.Network {
	managers := c.registry.GetEVMManagers()
	out := make([]provisioning.Network, 0, len(managers))
	for chainID, manager := range managers {
		decimals := 18
		if dynamic, ok := c.dynamicRuntime[chainID]; ok {
			decimals = dynamic.nativeDecimals
		}
		out = append(out, provisioning.Network{
			BlockchainID:          manager.GetBlockchainID(),
			ChainID:               chainID,
			NativeDecimals:        decimals,
			RequiredConfirmations: c.cfg.CanonicalConfirmations,
		})
	}
	return out
}

// canonicalProviderName is the stable, human-readable provenance label recorded
// on each canonical network's scanner lease and checkpoint.
func (c *evmChain) canonicalProviderName(chainID int64) string {
	if dynamic, ok := c.dynamicRuntime[chainID]; ok {
		return dynamic.provider
	}
	if c.builtinChainIDs[chainID] {
		switch chainID {
		case getEVMChainID(models.EthereumMainnet), getEVMChainID(models.EthereumTestnetSepolia):
			return "ethereum"
		case getBSCChainID(models.BSCMainnet), getBSCChainID(models.BSCTestnet):
			return "bsc"
		}
	}
	return "evm-" + strconv.FormatInt(chainID, 10)
}

// canonicalEtherscanClient builds the bounded Etherscan V2 history client, which
// also backs the terminal-watermark verifier. Built-in chains use the global
// settings; dynamic chains name an indexer_profile. A missing API key is refused
// so history can never silently no-op.
func (c *evmChain) canonicalEtherscanClient(chainID int64) (*etherscan.Client, error) {
	baseURL, apiKey, rps := c.cfg.EtherscanBaseURL, c.cfg.EtherscanAPIKey, c.cfg.EtherscanRPS
	dynamic := !c.builtinChainIDs[chainID]
	allowPrivate := false
	if dynamic {
		im, ok := c.dynamicIndexer[chainID]
		if !ok {
			return nil, fmt.Errorf("canonical EVM chain %d has no resolved indexer profile (blockchains.meta.indexer_profile)", chainID)
		}
		if im.BaseURL != "" {
			baseURL = im.BaseURL
		}
		if im.APIKeyEnv != "" {
			apiKey = os.Getenv(im.APIKeyEnv)
		}
		if im.RPS > 0 {
			rps = im.RPS
		}
		allowPrivate = im.AllowPrivate
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("canonical EVM chain %d requires an Etherscan API key", chainID)
	}
	if dynamic {
		return etherscan.NewClient(
			baseURL, apiKey, rps, httpclient.NewRestrictedTransport(allowPrivate),
		), nil
	}
	return etherscan.NewClient(baseURL, apiKey, rps, nil), nil
}

// selectCanonicalTerminalVerifier resolves the operator-approved terminal
// verifier. An empty selection is refused rather than defaulted: marking history
// terminal is a money-safety decision, and the only shipped verifier proves
// boundary-block availability, not index completeness.
func selectCanonicalTerminalVerifier(
	kind string, client historyevm.BoundaryBlockClient, mode config.Mode,
) (historyevm.TerminalVerifier, error) {
	switch strings.TrimSpace(kind) {
	case "":
		return nil, errors.New("EVM_CANONICAL_ENABLED requires an explicit EVM_CANONICAL_TERMINAL_VERIFIER; refusing to mark history terminal without an operator-approved verifier")
	case "provider_boundary_block":
		// On mainnet this verifier may not certify completion: it proves the
		// provider serves the frozen boundary block, not that its account/logs
		// index is complete through it, and nothing re-runs a completed wallet,
		// so an omitted deposit would be missed permanently. The activation stays
		// incomplete and lands in operator attention instead.
		if mode == config.ModeMainnet {
			return historyevm.NewUnprovableTerminalVerifier(
				"provider_boundary_block",
				"it proves the provider can serve the frozen boundary block, not that "+
					"the account or logs index is complete through it; configure a "+
					"verifier with a real indexed-through contract before completing "+
					"mainnet history")
		}
		return historyevm.NewProviderBoundaryBlockVerifier(client)
	default:
		return nil, fmt.Errorf("unknown EVM_CANONICAL_TERMINAL_VERIFIER %q", kind)
	}
}

func (c *evmChain) addEthereum(d Deps) error {
	network := c.ethNetwork()
	chainID := getEVMChainID(network)
	blockchainID := constants.GetEthereumBlockchainID(network)

	rpcClient, err := eth_client.NewRestrictedEthereumClient(c.cfg.EthereumNodeUrl, c.cfg.EthereumRPS, true)
	if err != nil {
		return fmt.Errorf("create ethereum rpc client: %w", err)
	}
	keepRPC := false
	defer func() {
		if !keepRPC {
			rpcClient.Close()
		}
	}()
	preflightContext := d.Context
	if preflightContext == nil {
		preflightContext = context.Background()
	}
	admissionTimeout := d.DynamicEVMAdmissionTimeout
	if admissionTimeout <= 0 {
		admissionTimeout = 15 * time.Second
	}
	preflightContext, cancel := context.WithTimeout(preflightContext, admissionTimeout)
	err = runtimeconfig.VerifyRPCChainID(preflightContext, rpcClient, chainID)
	cancel()
	if err != nil {
		return fmt.Errorf("verify ethereum node identity: %w", &builtinEVMNodeAdmissionError{cause: err})
	}
	ethClient := ethereum.NewEthereum(rpcClient, chainID)

	generator := wallet.NewBIP44KeyGenerator(c.cfg.EthereumMnemonic, c.cfg.EthereumPassphrase)
	manager := evm_wallet.NewWalletManager(generator, ethClient, d.Repos, blockchainID, utils.EthereumCoinType)
	mainWallet, err := manager.GetMainWallet()
	if err != nil {
		return fmt.Errorf("derive ethereum main wallet: %w", err)
	}
	if err := admitBuiltinEVMSignerBinding(
		d.Context,
		d.DB,
		c.cfg.Mode,
		blockchainID,
		ethereumEnvSignerProfile,
		mainWallet.GetAddress().String(),
		generator.GetDerivationPath(utils.EthereumCoinType, 0, 0, 0),
	); err != nil {
		return fmt.Errorf("admit ethereum signer binding: %w", err)
	}
	if err := manager.Init(); err != nil {
		return fmt.Errorf("initialize ethereum wallet manager: %w", err)
	}
	if err := c.registry.RegisterEVMManager(chainID, manager); err != nil {
		return fmt.Errorf("register ethereum wallet manager: %w", err)
	}
	c.canonicalRPC[chainID] = rpcClient
	c.builtinChainIDs[chainID] = true
	keepRPC = true
	return nil
}

func (c *evmChain) addBSC(d Deps) error {
	network := c.bscNetwork()
	chainID := getBSCChainID(network)
	blockchainID := constants.GetBSCBlockchainID(network)

	rpcClient, err := eth_client.NewRestrictedEthereumClient(c.cfg.BSCNodeUrl, c.cfg.BSCRPS, true)
	if err != nil {
		return fmt.Errorf("create bsc rpc client: %w", err)
	}
	keepRPC := false
	defer func() {
		if !keepRPC {
			rpcClient.Close()
		}
	}()
	preflightContext := d.Context
	if preflightContext == nil {
		preflightContext = context.Background()
	}
	admissionTimeout := d.DynamicEVMAdmissionTimeout
	if admissionTimeout <= 0 {
		admissionTimeout = 15 * time.Second
	}
	preflightContext, cancel := context.WithTimeout(preflightContext, admissionTimeout)
	err = runtimeconfig.VerifyRPCChainID(preflightContext, rpcClient, chainID)
	cancel()
	if err != nil {
		return fmt.Errorf("verify bsc node identity: %w", &builtinEVMNodeAdmissionError{cause: err})
	}
	bscClient := ethereum.NewEthereum(rpcClient, chainID)

	generator := wallet.NewBIP44KeyGenerator(c.cfg.BSCMnemonic, c.cfg.BSCPassphrase)
	manager := evm_wallet.NewWalletManager(generator, bscClient, d.Repos, blockchainID, utils.EthereumCoinType)
	mainWallet, err := manager.GetMainWallet()
	if err != nil {
		return fmt.Errorf("derive bsc main wallet: %w", err)
	}
	if err := admitBuiltinEVMSignerBinding(
		d.Context,
		d.DB,
		c.cfg.Mode,
		blockchainID,
		bscEnvSignerProfile,
		mainWallet.GetAddress().String(),
		generator.GetDerivationPath(utils.EthereumCoinType, 0, 0, 0),
	); err != nil {
		return fmt.Errorf("admit bsc signer binding: %w", err)
	}
	if err := manager.Init(); err != nil {
		return fmt.Errorf("initialize bsc wallet manager: %w", err)
	}
	if err := c.registry.RegisterEVMManager(chainID, manager); err != nil {
		return fmt.Errorf("register bsc wallet manager: %w", err)
	}
	c.canonicalRPC[chainID] = rpcClient
	c.builtinChainIDs[chainID] = true
	keepRPC = true
	return nil
}

func (c *evmChain) ethNetwork() models.EthereumNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.EthereumMainnet
	}
	return models.EthereumTestnetSepolia
}

func (c *evmChain) bscNetwork() models.BSCNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.BSCMainnet
	}
	return models.BSCTestnet
}

func getEVMChainID(network models.EthereumNetwork) int64 {
	switch network {
	case models.EthereumMainnet:
		return 1
	case models.EthereumTestnetSepolia:
		return 11155111
	}
	return 1
}

func getBSCChainID(network models.BSCNetwork) int64 {
	switch network {
	case models.BSCMainnet:
		return 56
	case models.BSCTestnet:
		return 97
	}
	return 56
}

// The optional composition interfaces are discovered by type assertion, so a
// signature drift would silently drop the runtime; these make it a build failure.
var (
	_ Chain                          = (*evmChain)(nil)
	_ TaskProvider                   = (*evmChain)(nil)
	_ TaskSetValidator               = (*evmChain)(nil)
	_ RouteProvider                  = (*evmChain)(nil)
	_ RuntimeNetworkProvider         = (*evmChain)(nil)
	_ DepositWalletAllocatorProvider = (*evmChain)(nil)
	_ Provisioner                    = (*evmChain)(nil)
	_ ActivationHookProvider         = (*evmChain)(nil)
	_ PublicAssetCapabilityProvider  = (*evmChain)(nil)
	_ SweepSessionOpenerProvider     = (*evmChain)(nil)
	_ LiveRevisionProvider           = (*evmChain)(nil)
	_ TokenDescriberProvider         = (*evmChain)(nil)
)

// SweepSessionOpeners hands the console the lane's own session tick under
// every EVM network the lane composed; nil when EVM_SWEEP_ENABLED is unset.
// ponytail: one SweepWorker drives every EVM network, so "sweep now" on one
// of them ticks them all, exactly as the scheduler does each poll interval;
// scope QueueDueEVMSessions to one network if that side effect ever matters.
func (c *evmChain) SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener {
	if c.sweepWorker == nil {
		return nil
	}
	openers := make(map[uuid.UUID]SweepSessionOpener, len(c.sweepNetworkIDs))
	for networkID := range c.sweepNetworkIDs {
		openers[networkID] = c.sweepWorker
	}
	return openers
}

// LiveRevisions hands the console each network scanner's current allowlist
// revision, so an admission can report whether this process already decodes
// the token.
func (c *evmChain) LiveRevisions() map[uuid.UUID]func() int64 {
	if c.bundle == nil {
		return nil
	}
	return c.bundle.LiveRevisions()
}

// TokenDescribers hands the console an ERC-20 describer per network, over the
// same raw JSON-RPC client the canonical scanner reads with. Init dials the
// clients before the chain joins a.Chains; nil guards the alternate
// composition roots that never called Init.
func (c *evmChain) TokenDescribers() map[uuid.UUID]tokenmeta.Describer {
	if c.registry == nil {
		return nil
	}
	describers := make(map[uuid.UUID]tokenmeta.Describer)
	for chainID, manager := range c.registry.GetEVMManagers() {
		node, ok := c.canonicalRPC[chainID]
		if !ok || node == nil || manager == nil {
			continue
		}
		describers[manager.GetBlockchainID()] = evmtokenmeta.NewERC20Describer(node)
	}
	return describers
}
