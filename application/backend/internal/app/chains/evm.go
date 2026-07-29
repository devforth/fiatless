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
	"github.com/gorilla/mux"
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
	ethereum_routes "fiatless/internal/routes/ethereum"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/internal/walletsync"
	evm_sync "fiatless/internal/walletsync/evm"
	"fiatless/pkg/blockchains/ethereum"
	eth_client "fiatless/pkg/blockchains/ethereum/utils/client"
	eth_wallet "fiatless/pkg/blockchains/ethereum/utils/wallet"
	"fiatless/pkg/httpclient"
	"fiatless/pkg/registry"
	"fiatless/pkg/services/etherscan"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

// evmConfig holds every EVM-compatible chain's settings. Ethereum and BSC are
// modeled as one module because they share a single chain-ID-keyed registry and
// one /evm route group. Database-configured networks join that registry only
// after resolving deployment-owned node, indexer, and signer profiles supplied
// by the process composition root.
type evmConfig struct {
	// Mode is injected from the validated process config by Init. It deliberately
	// has no env tag: config.Config.Mode is the single source for composition.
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

	// Retained only for the non-canonical testnet legacy metadata reader. The v1
	// profile schema owns its per-network rate in Config.DynamicEVM instead.
	DynamicEVMRPS float64 `env:"DYNAMIC_EVM_RPS, default=10"`

	// Wallet history sync (internal/walletsync) through Etherscan V2. The
	// global flag covers built-in Ethereum/BSC; dynamic chains additionally
	// opt in via blockchains.meta.indexer.
	WalletSyncEnabled       bool    `env:"EVM_WALLET_SYNC_ENABLED, default=false"`
	EtherscanBaseURL        string  `env:"ETHERSCAN_BASE_URL, default=https://api.etherscan.io/v2/api"`
	EtherscanRPS            float64 `env:"ETHERSCAN_RPS, default=2"`
	EtherscanPageSize       int     `env:"ETHERSCAN_PAGE_SIZE, default=100"`
	EtherscanMaxPages       int     `env:"ETHERSCAN_MAX_PAGES_PER_RUN, default=5"`
	WalletSyncConfirmations int64   `env:"EVM_WALLET_SYNC_CONFIRMATIONS, default=12"`

	// Canonical EVM runtime (internal/chainsync/evm/runtime). Default OFF. When
	// enabled the chain composes the canonical live/confirmation/watchdog/history
	// pipeline: node RPC is the only live source, history is bounded to a frozen
	// boundary, and wallet allocation atomically enqueues H-bounded history jobs.
	// It replaces (never runs alongside) the legacy EVMBlocks + WalletSync tasks.
	//
	// Enabling canonical mode is deliberately fail-closed. It requires
	// pre-provisioned runtime identity, confirmation policy and canonical asset
	// rows per network, and an operator-approved terminal-watermark verifier
	// (CanonicalTerminalVerifier). With the verifier unset the chain refuses to
	// start canonical mode rather than silently trusting a weaker proxy — the
	// mainnet decision the v1 plan reserves for an ADR.
	CanonicalEnabled          bool   `env:"EVM_CANONICAL_ENABLED, default=false"`
	CanonicalTerminalVerifier string `env:"EVM_CANONICAL_TERMINAL_VERIFIER"`
	// CanonicalRuntime exposes every bounded runtime/history/scheduling knob.
	// Zero values have audited safe defaults in the runtime resolvers; explicit
	// invalid values are rejected during startup rather than being corrected.
	CanonicalRuntime evmruntime.Config
	// CanonicalConfirmations is the count-based confirmation requirement seeded
	// into the confirmation policy on testnet auto-provisioning.
	CanonicalConfirmations int64 `env:"EVM_CANONICAL_CONFIRMATIONS, default=12"`

	// Outbound is disabled by default. Enabling it requires a complete,
	// deployment-owned fee/cap policy for every admitted runtime network.
	Outbound evmOutboundConfig

	// Sweep is independently disabled by default. Its strict policy parser is
	// present now, but no task or route is composed before execution gates land.
	Sweep evmSweepConfig
}

// evmIndexerMeta is the optional blockchains.meta.indexer block a dynamic EVM
// chain uses to opt into wallet history sync. It stores the NAME of the env
// var holding the API key, never the key itself.
type evmIndexerMeta struct {
	Enabled       bool    `json:"enabled"`
	Provider      string  `json:"provider"`
	BaseURL       string  `json:"base_url"`
	APIKeyEnv     string  `json:"api_key_env"`
	Confirmations int64   `json:"confirmations"`
	RPS           float64 `json:"rps"`
	AllowPrivate  bool    `json:"-"`
}

type evmChain struct {
	cfg      evmConfig
	registry *registry.Registry
	deps     Deps

	// builtinChainIDs marks the config-wired chains (Ethereum/BSC), which use
	// the global Etherscan settings; dynamic chains need meta.indexer.
	builtinChainIDs map[int64]bool
	// dynamicIndexer holds the decoded meta.indexer of dynamic chains that
	// opted into sync, keyed by numeric EVM chain id.
	dynamicIndexer map[int64]evmIndexerMeta
	dynamicRuntime map[int64]dynamicEVMRuntime
	// dynamicSweepResolver holds the sweep signer a dynamic network composed
	// while its resolved secret was still in scope. Keeping the RESOLVER rather
	// than the mnemonic is what lets a dynamic chain sweep without the resolved
	// signer profile becoming long-lived application state.
	dynamicSweepResolver map[int64]*registryEVMSweepSourceSignerResolver

	engine  *walletsync.Engine
	sources map[int64]walletsync.Source

	// canonicalRPC captures the raw JSON-RPC client per numeric chain id as each
	// manager is wired. The canonical runtime consumes node RPC directly through
	// the chainevm.RPC/ChainIDRPC capability, which the manager's wrapped
	// EthClient does not expose.
	canonicalRPC map[int64]*eth_client.EthereumClient
	// bundle is the composed canonical EVM runtime. It is non-nil only after a
	// successful Provision; only then does it own the chain's tasks and the
	// atomic wallet-activation hook, and only then are legacy tasks suppressed.
	bundle *evmruntime.Bundle
	// withdrawalWorker drives durable outbound withdrawals against real nodes.
	// Built during Provision alongside the bundle; nil unless canonical.
	withdrawalWorker *evmoutbound.Worker
	// sweepWorker drives the durable consolidation lane that refills the
	// treasury. Built during Provision; nil unless EVM_SWEEP_ENABLED is set.
	sweepWorker *evmsweep.SweepWorker
	// sweepNetworkIDs is the set of networks the composed sweep worker actually
	// took. It is NOT the bundle's network set: buildSweepWorker skips a network
	// it cannot compose a lane for so one misconfigured chain does not suppress
	// the others, and a capability published per chain family would then
	// advertise consolidation for exactly the networks that were skipped.
	sweepNetworkIDs map[uuid.UUID]struct{}
	// assetRevisions is the immutable allowlist revision every decoder this
	// process composed for each network is pinned to. Published with that
	// network's capability; see pinAssetRevision.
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

// RuntimeBlockchainIDs reports only EVM networks with an initialized manager.
// Unlike BlockchainIDs, it includes database-configured dynamic EVM networks
// and excludes an unconfigured built-in Ethereum or BSC network.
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
	// manager exists. The lane itself is composed by Provision, which is the only
	// point where the canonical runtime, the node clients and the fee policy are
	// all available.
	_, sweepEnabled, err := c.cfg.Sweep.resolve()
	if err != nil {
		return false, fmt.Errorf("resolve EVM sweep configuration: %w", err)
	}
	if sweepEnabled && !c.cfg.CanonicalEnabled {
		// Sweeping reads confirmed balances from canonical ingestion and settles
		// against canonical transactions. On the legacy indexer path neither
		// exists, so the lane would start, claim nothing and report success.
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

	// Reject an unsafe built-in mainnet configuration before wallet-manager
	// initialization can create custody metadata. Dynamic rows are checked after
	// their read-only catalog load and before any dynamic manager is initialized.
	hasConfiguredBuiltins := c.cfg.EthereumMnemonic != "" || c.cfg.BSCMnemonic != ""
	if err := requireCanonicalEVM(c.cfg.Mode, c.cfg.CanonicalEnabled, hasConfiguredBuiltins); err != nil {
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
	if err := requireCanonicalEVM(c.cfg.Mode, c.cfg.CanonicalEnabled, c.registry.HasEVMManagers()); err != nil {
		return false, err
	}
	// Canonical mode owns history through its own bounded worker; the legacy
	// recurring indexer sync must not also run. Provision (called by the
	// composition root after Init) composes the canonical runtime.
	if !c.cfg.CanonicalEnabled {
		c.initWalletSync(d)
	}

	return c.registry.HasEVMManagers(), nil
}

func requireCanonicalEVM(mode config.Mode, canonicalEnabled, hasNetworks bool) error {
	if hasNetworks && mode == config.ModeMainnet && !canonicalEnabled {
		return errors.New("mainnet EVM requires EVM_CANONICAL_ENABLED=true; legacy EVMBlocks/WalletSync ingestion is not admitted")
	}
	return nil
}

// refuseMainnetEVMConsolidation keeps the composed consolidation lane off
// mainnet until R4 makes it meet acceptance.
//
// The lane composes and its unit fixtures pass, which is exactly why the
// refusal is needed: what fails is production behaviour. A settled item never
// leaves `reserved`, so migration 25's unique active address lane locks that
// address — and every other asset at it — out of all later sessions; the ERC-20
// leg reuses a fee quote its own gas top-up outlived; and real dynamic-EVM
// composition drops the signer and SLIP-44 data buildSweepWorker derives from,
// so the only mainnet-shaped configuration that has ever composed is one
// production cannot produce.
//
// It refuses in Init, before any wallet manager, custody binding, asset
// admission or task exists. Mainnet deposit ingestion is untouched: leaving
// EVM_SWEEP_ENABLED unset composes exactly as before. Mainnet withdrawals keep
// their own separate gate — refuseMainnetEVMOutboundWithoutSweep — which this
// refusal does not weaken and does not bypass. That gate's own remedy ("set
// EVM_SWEEP_ENABLED") lands here while this holds, so the exit below names
// EVM_OUTBOUND_ENABLED too: without it the two refusals point at each other.
func refuseMainnetEVMConsolidation(sweepEnabled bool, mode config.Mode) error {
	if !sweepEnabled || mode != config.ModeMainnet {
		return nil
	}
	return errors.New(
		"EVM_SWEEP_ENABLED=true is refused on mainnet: the consolidation lane cannot " +
			"meet acceptance — a settled item never leaves reserved so an address sweeps " +
			"only once, the ERC-20 leg reuses a fee quote expired by its own gas top-up, " +
			"and real dynamic-EVM composition drops the signer data the lane derives " +
			"from. R4 in docs/V1-DEFINITION-OF-DONE.md removes this refusal once its " +
			"acceptance fixtures pass through real composition; until then run mainnet " +
			"EVM deposit-only: unset EVM_SWEEP_ENABLED, and EVM_OUTBOUND_ENABLED with " +
			"it, because mainnet outbound is refused without a consolidation lane")
}

func (c *evmChain) RegisterRoutes(router *mux.Router) {
	var backfill ethereum_routes.WalletBackfillTrigger
	if c.engine != nil {
		backfill = c.scheduleBackfill
	}
	ethereum_routes.NewHandler(c.registry, c.deps.Repos, c.deps.Scheduler, c.deps.TaskFactory, backfill).Register(router)
}

func (c *evmChain) Tasks() []tasks.Task {
	// Canonical mode owns the complete EVM task set — bounded live, confirmation,
	// watchdog and history workers — and deliberately emits NO legacy EVMBlocks or
	// WalletSync tasks. The bundle is non-nil only after a successful Provision,
	// so a mis-sequenced startup emits nothing rather than falling back to the
	// legacy indexer-driven path.
	if c.cfg.CanonicalEnabled {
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

	var out []tasks.Task
	for _, manager := range c.registry.GetEVMManagers() {
		if manager.GetEthClient() == nil {
			continue
		}
		out = append(out, c.deps.TaskFactory.CreateEVMBlocksTask(manager.GetBlockchainID(), 30*time.Second, 30*time.Second, manager, c.deps.Repos))
	}
	for _, source := range c.sources {
		out = append(out, c.deps.TaskFactory.CreateWalletSyncTask(source, c.engine, 5*time.Minute, time.Minute))
	}
	return out
}

// ValidateTasks proves that canonical mode owns one live, confirmation, and
// watchdog task per provisioned network plus exactly one global bounded-history
// task. It is called before the scheduler registers any job.
func (c *evmChain) ValidateTasks(provided []tasks.Task) error {
	if !c.cfg.CanonicalEnabled {
		return nil
	}
	if c.bundle == nil || !c.bundle.Ready() {
		return errors.New("canonical EVM runtime is not provisioned")
	}
	return validateCanonicalEVMTasks(
		c.bundle.NetworkIDs(), c.withdrawalWorker != nil, c.sweepWorker != nil, provided)
}

func validateCanonicalEVMTasks(
	networkIDs []uuid.UUID, outbound, sweep bool, provided []tasks.Task,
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
	// The lane names its own loops. Restating them here is how one goes missing:
	// a loop added to Tasks and forgotten here refuses every canonical EVM start
	// the moment sweeping is switched on.
	if sweep {
		for _, name := range evmsweep.SweepTaskNames() {
			expected[name] = struct{}{}
		}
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

// Provision composes and provisions the canonical EVM runtime when
// EVM_CANONICAL_ENABLED is set. It is a no-op otherwise, so default deployments
// keep the legacy behaviour byte-for-byte. It runs after Init (so every manager
// and its raw RPC client exist) and before any task or deposit-wallet worker
// starts, satisfying chains.Provisioner.
//
// Provision is fail-closed: NewBundle reads immutable per-network runtime
// identity, confirmation policy and canonical asset rows and performs node
// identity/finality preflights; bundle.Provision then freezes the authoritative
// H/H+1 checkpoint. Any missing provisioning or misrouted endpoint returns an
// error and leaves the chain on no tasks rather than partially live.
func (c *evmChain) Provision(ctx context.Context) error {
	if !c.cfg.CanonicalEnabled {
		// EVM's gate lives in Init as requireCanonicalEVM, which fires earlier
		// and is scoped to "has configured networks" — the right condition for a
		// chain whose networks are themselves optional. Duplicating it here
		// would refuse an EVM chain that has no networks at all.
		return nil
	}
	networks, err := c.canonicalNetworks()
	if err != nil {
		return err
	}
	// Read before the first loader composes. The live runtime, the bounded
	// history lane, the withdrawal lane and the consolidation lane all select
	// their assets between this read and the one at the end of Provision. The
	// canonical seeder below is not a loader and never supersedes a revision —
	// it creates revision 1 only when a network has none — so it sits inside the
	// window without moving it.
	revisionsBefore, err := evmAllowlistRevisions(ctx, c.deps.DB, networks)
	if err != nil {
		return err
	}
	// Testnet auto-seeds the per-network canonical config (identity, allowlist
	// revision, native asset, confirmation policy). Mainnet is deliberately left
	// to an explicit, audited operator provisioning step — those rows are the
	// money-safety contract and must not be created implicitly at startup.
	if c.cfg.Mode != config.ModeMainnet {
		if err := provisioning.SeedEVMCanonical(ctx, c.deps.DB, c.canonicalSeedNetworks(), c.cfg.CanonicalRuntime.Owner); err != nil {
			return fmt.Errorf("seed canonical EVM config: %w", err)
		}
	}
	if err := c.validateDynamicNativeDecimals(ctx); err != nil {
		return fmt.Errorf("validate dynamic EVM native decimals: %w", err)
	}
	bundle, err := evmruntime.NewBundle(ctx, c.deps.DB, networks, c.canonicalRuntimeConfig())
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
	// Mainnet outbound stays refused while nothing refills the treasury.
	// Withdrawals spend only the treasury and deposits land on per-index
	// addresses, so without a running consolidation lane every payout
	// eventually fails as insufficient funds while customer deposits sit
	// unspendable. Deposit-only mainnet is allowed.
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
// consolidation lane is actually composed in the same process.
//
// The condition is the composed worker, not EVM_SWEEP_ENABLED. The flag says
// what the operator asked for; the worker says what will run. Every reachability
// gate the lane depends on — a sweepable asset, a fee policy, a signer per
// network — is checked while building it, so a deployment that sets the flag and
// fails any of them has no lane, and admitting withdrawals on the strength of
// the flag would be admitting them against a treasury nothing refills.
//
// While refuseMainnetEVMConsolidation holds, no mainnet start can reach this
// with a composed lane, so mainnet EVM outbound is closed in practice. That is
// this gate's own conclusion from its own premise, not a second refusal: the
// treasury has no consolidation refilling it. U4 restores the lane and this
// opens again on its existing terms.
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

// evmSweepSignerRouter dispatches one source-signer request to the resolver of
// the network it names.
//
// evmsweep.ExecutionStore holds exactly one resolver while this chain runs many
// networks, and each network has its own mnemonic and BIP-44 coin type. A
// request answered by another network's resolver would either fail custody or,
// far worse, succeed with a key derived from the wrong mnemonic.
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

// buildSweepWorker composes the durable EVM consolidation lane. It returns
// (nil, nil, nil) when EVM_SWEEP_ENABLED is unset, which is the default.
//
// The second return value is the set of networks the worker actually took. It
// is returned rather than inferred because it is NOT the configured set and not
// the bundle's: a network whose lane cannot compose is skipped so it does not
// suppress the others, and the public sweep capability must name the survivors
// exactly.
//
// Unlike the withdrawal worker it has no mainnet requirement of its own: a
// deployment that never sweeps leaves balances sitting on deposit addresses,
// which is a cost and an operational choice rather than stuck customer money.
// It does need mainnet's assets to have been admitted by an operator — see
// admitOrAssertEVMSweepAssets — and that refusal alone is survivable, which is
// what resolveEVMSweepWorker decides at the call site.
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
	// One misconfigured network must not take the others' lane down with it: a
	// single unready dynamic chain used to make buildSweepWorker refuse, which
	// suppressed sweeping for Ethereum and BSC too. A skipped chain is logged at
	// ERROR naming itself and its reason, and if NOTHING composes the worker is
	// refused outright — a sweep worker with no networks is a lane that reports
	// success and consolidates nothing.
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
		// The sweep planner prices its transfers with the OUTBOUND fee model, so
		// the same per-chain policy is required. Without it a plan cannot bound
		// what it is allowed to spend on gas.
		feePolicy, ok := feePolicies[chainID]
		if !ok {
			skip(chainID, errors.New(
				"no fee policy: sweeping prices its transfers with the outbound fee "+
					"model, so EVM_OUTBOUND_POLICIES_JSON must cover this chain"))
			continue
		}
		// A dynamic network composed its resolver during Init, where its
		// resolved secret was in scope; a built-in derives one here from the
		// process config. Either way the mnemonic is never read back out of
		// retained state.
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

		if err := c.admitOrAssertEVMSweepAssets(
			ctx, blockchainID, policies.EIP155AssetKeys(chainID)); err != nil {
			return nil, nil, err
		}
	}

	if len(networks) == 0 {
		// Carry every chain's own reason: an operator reading this has to be
		// able to act on it, and the aggregate alone names no setting.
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
		LeaseDuration:    c.cfg.Sweep.LeaseDuration,
		PlanningPageSize: c.cfg.Sweep.PageSize,
		PollInterval:     c.cfg.Sweep.PollInterval,
	}
}

// sweepKeyMaterial returns the mnemonic, passphrase and BIP-44 coin type the
// sweep signer for a BUILT-IN chain must derive from. A dynamic network is not
// answered here: its resolved signer profile is deliberately not retained, so
// it composes its resolver during Init instead and buildSweepWorker reads that.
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
// front half needs. All four are the same client: the split is by capability,
// not by connection, so an observation path cannot reach a signing call.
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

// errEVMSweepAwaitingOperator means the deployment asked for sweeping and the
// database has not been told to allow it by an accountable human.
//
// It is the ONE composition failure that does not stop the chain: see
// resolveEVMSweepWorker.
var errEVMSweepAwaitingOperator = errors.New(
	"EVM sweeping awaits an operator's asset admission")

// admitOrAssertEVMSweepAssets opens the database gate the lane's selectors read,
// or on mainnet proves an operator already opened it.
//
// chain_asset_states.sweep_enabled defaults false, migration 13 forced every
// EIP-155 asset back to false, and no production code writes it for this family,
// so without something here the whole lane composes, starts, reports healthy and
// consolidates nothing — the failure this codebase has shipped most.
//
// # Why mainnet is different
//
// EVM_SWEEP_ENABLED is process configuration: whoever can set an environment
// variable could open a money path on mainnet with no reviewer, no reason and no
// audit row. Mainnet already refuses to seed its own canonical rows for the same
// reason (see Provision), and internal/ops owns the audited alternative —
// `fiatless enable-asset -sweep` writes this exact column with an operator, a
// reason, a verification source and an audit_events row. So on mainnet this
// asserts rather than writes, and names that command when it finds nothing.
//
// refuseMainnetEVMConsolidation currently stops a mainnet start before this
// runs. The mainnet arm is kept exercised rather than deleted because it is the
// admission U4 re-opens, and a gate that stopped being tested while it was
// unreachable is a gate that comes back wrong.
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
		return refuseUnpolicedEVMSweepAssets(c.deps.DB, blockchainID, assetKeys)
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
	// Deliberately NOT wrapped in errEVMSweepAwaitingOperator. That sentinel
	// downgrades to "no lane, loud log" because the operator has not yet opened
	// a gate; this is the opposite state — a gate opened wider than the policy —
	// and the remedy is not the command that sentinel's message prints.
	return refuseUnpolicedEVMSweepAssets(c.deps.DB, blockchainID, assetKeys)
}

// assertEVMPolicyAssetsSweepable requires EVERY asset EVM_SWEEP_POLICIES_JSON
// names on this network to be active and sweep_enabled, and names the first one
// that is not.
//
// Counting sweep-enabled assets network-wide answers a different question. One
// unrelated admitted asset satisfies that count, so the lane composes, publishes
// the sweep capability and claims sessions while the asset the operator actually
// configured has no admission the selectors can match — the silent no-op this
// whole guard exists to prevent, moved down one level.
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
	// assetKeys arrives sorted from PolicySet.EIP155AssetKeys, so the asset the
	// refusal names is the same one on every replica and every restart.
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

// refuseUnpolicedEVMSweepAssets is the CONVERSE of
// assertEVMPolicyAssetsSweepable, and the pair is what makes the published
// capability true.
//
// That function proves policy ⊆ admitted. This one proves admitted ⊆ policy,
// and the missing direction is the one an operator reaches by hand:
// `enable-asset -sweep` on a token EVM_SWEEP_POLICIES_JSON does not name. The
// write succeeds — ops has no policy set to check against — the lane still
// composes because the policy's own assets are all admitted, and
// PublicAssetCapabilities then reports sweeping for that whole standard on the
// network. ListExternalAssets intersects a true persisted flag with a true
// runtime capability and publishes `sweep: true` for a token whose planner,
// keyed on the policy set, can never select it.
//
// evmsweep/policy.go names this outcome exactly: "the database would advertise
// a capability the lane does not have".
//
// Refusing the composition rather than skipping the network is deliberate. The
// database and this process disagree about which money the lane may move, and
// a lane composed under that disagreement is the "reports success while
// consolidating nothing" failure every other guard in this file exists to
// prevent. Both remedies are named because either is legitimate: widen the
// policy, or turn the gate back off.
func refuseUnpolicedEVMSweepAssets(
	db *gorm.DB, blockchainID uuid.UUID, assetKeys []string,
) error {
	var unpoliced []struct {
		AssetKey string `gorm:"column:asset_key"`
	}
	// NOT IN is written as a NOT EXISTS-free anti-join on a bound list because
	// assetKeys is never empty here: assertEVMPolicyAssetsSweepable runs first
	// and refuses an empty policy outright. A nil list would make `NOT IN ()`
	// match nothing and silently pass every asset.
	if len(assetKeys) == 0 {
		return fmt.Errorf(
			"refusing to check sweep admissions on %s against an empty policy set",
			blockchainID)
	}
	if err := db.Raw(`
		SELECT asset.asset_key
		  FROM chain_assets AS asset
		  JOIN chain_asset_states AS asset_state
		    ON asset_state.chain_asset_id = asset.id
		   AND asset_state.blockchain_id = asset.blockchain_id
		 WHERE asset.blockchain_id = ?
		   AND asset_state.state = 'active'
		   AND asset_state.sweep_enabled
		   AND asset.asset_key NOT IN ?
		 ORDER BY asset.asset_key
	`, blockchainID, assetKeys).Scan(&unpoliced).Error; err != nil {
		return fmt.Errorf("list unpoliced sweep assets on %s: %w", blockchainID, err)
	}
	if len(unpoliced) == 0 {
		return nil
	}
	return fmt.Errorf(
		"asset %q on %s has sweep_enabled but EVM_SWEEP_POLICIES_JSON does not "+
			"name it, so the sweep planner can never select it while the merchant "+
			"API advertises consolidation for it. Either add it to "+
			"EVM_SWEEP_POLICIES_JSON, or withdraw the gate:\n"+
			"  fiatless enable-asset -chain %s -asset <chain_asset_id> \\\n"+
			"    -operator <name> -verified-by <how> -reason <why>",
		unpoliced[0].AssetKey, blockchainID, blockchainID)
}

// resolveEVMSweepWorker decides what a sweep-composition failure costs.
//
// Everything buildSweepWorker refuses is a misconfiguration of THIS process — a
// missing fee policy, an unwired node, a signer it cannot derive — and stopping
// the chain is right, because a lane that half-composes is a lane that looks
// enabled and moves nothing.
//
// The operator admission is the exception. Deposits do not need the sweep lane,
// and aborting Provision over it would take down deposit ingestion, the
// confirmation runtime and the whole chain for a capability the operator can
// switch on in one command. It is downgraded to no lane plus a loud log; if
// withdrawals are also enabled, refuseMainnetEVMOutboundWithoutSweep still
// refuses the start, because THAT combination strands customer payouts.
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
// lane's selectors actually read. Its caller decides when that is allowed.
//
// Restricted to the assets the policy set names, and to active ones because the
// capability CHECK refuses the flag on any other state. Admitting a whole
// network would advertise a capability the lane does not have for tokens with no
// policy: they can never be planned, so nothing would fail visibly.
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
		Owner: owner, LeaseDuration: c.cfg.Outbound.LeaseDuration,
		ObservationTimeout: c.cfg.Outbound.ObservationTimeout,
		BroadcastTimeout:   c.cfg.Outbound.BroadcastTimeout,
		RetryDelay:         c.cfg.Outbound.RetryDelay,
	}, networks)
}

// withdrawalTasks are the four recurring outbound jobs: broadcast forward
// progress, canonical settlement, expired-lease recovery, and ambiguity
// reconciliation through known-hash lookup or exact-byte rebroadcast.
func (c *evmChain) withdrawalTasks() []tasks.Task {
	broadcast := c.cfg.Outbound.BroadcastPollInterval
	settlement := c.cfg.Outbound.SettlementPollInterval
	recovery := c.cfg.Outbound.RecoveryPollInterval
	reconciliation := c.cfg.Outbound.ReconciliationPollInterval
	broadcastTimeout := c.cfg.Outbound.LeaseDuration + c.cfg.Outbound.BroadcastTimeout + 10*time.Second
	return []tasks.Task{
		{Name: "canonical-evm-withdrawal-broadcast", Timeout: broadcastTimeout, CycleDelay: &broadcast, Do: c.withdrawalWorker.ProcessNext},
		{Name: "canonical-evm-withdrawal-settlement", Timeout: time.Minute, CycleDelay: &settlement, Do: c.withdrawalWorker.SettleNext},
		{Name: "canonical-evm-withdrawal-recovery", Timeout: time.Minute, CycleDelay: &recovery, Do: c.withdrawalWorker.RecoverExpired},
		{Name: "canonical-evm-withdrawal-reconciliation", Timeout: broadcastTimeout, CycleDelay: &reconciliation, Do: c.withdrawalWorker.ReconcileNext},
	}
}

// ActivationHook exposes the canonical history activation enqueuer so the
// composition root can attach it to the deposit-wallet allocation transaction.
// It returns nil unless canonical mode is enabled and provisioned, satisfying
// chains.ActivationHookProvider.
func (c *evmChain) ActivationHook() walletallocation.ActivationHook {
	if c.bundle == nil {
		return nil
	}
	return c.bundle.ActivationHook()
}

// PublicAssetCapabilities exposes only the asset workflows backed by the
// provisioned canonical runtime, per NETWORK.
//
// Sweeping is the reason this is not one answer for the whole chain family. One
// evmChain composes many networks and buildSweepWorker deliberately skips a
// network whose lane cannot compose — a missing fee policy, an unwired node, a
// signer it cannot derive — so that one misconfigured dynamic chain does not
// stop Ethereum and BSC consolidating. A capability that reported
// `c.sweepWorker != nil` for every network in the bundle therefore advertised
// consolidation for exactly the networks that were skipped: the lane's own
// selectors never see them, so their deposits accumulate unswept while the API
// says otherwise.
//
// The allowlist revision is per network for the same reason: each has its own
// revision sequence, and an admission on one network must not close another.
func (c *evmChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil || !c.bundle.Ready() {
		return nil
	}
	networkIDs := c.bundle.NetworkIDs()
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
				DepositEnabled:    true,
				WithdrawalEnabled: c.withdrawalWorker != nil,
				SweepEnabled:      c.sweepWorker != nil && sweeping,
			})
		}
	}
	return capabilities
}

// canonicalNetworks assembles one runtime.Network per initialized EVM manager
// from the captured raw node client, a bounded history client and an
// operator-approved terminal verifier. It fails closed if any dependency is
// missing so canonical mode never runs partially.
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
		verifier, err := selectCanonicalTerminalVerifier(c.cfg.CanonicalTerminalVerifier, history)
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

// canonicalSeedNetworks maps the initialized EVM managers to the seeder input
// used for testnet auto-provisioning.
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

// canonicalEtherscanClient builds the bounded Etherscan V2 history client for a
// canonical network. Built-in chains use the global Etherscan settings; dynamic
// chains must supply blockchains.meta.indexer. The same client also backs the
// terminal-watermark verifier. It fails closed when no API key is available so
// canonical history can never silently no-op.
func (c *evmChain) canonicalEtherscanClient(chainID int64) (*etherscan.Client, error) {
	baseURL, apiKey, rps := c.cfg.EtherscanBaseURL, c.cfg.EtherscanAPIKey, c.cfg.EtherscanRPS
	dynamic := !c.builtinChainIDs[chainID]
	allowPrivate := false
	if dynamic {
		im, ok := c.dynamicIndexer[chainID]
		if !ok {
			return nil, fmt.Errorf("canonical EVM chain %d has no indexer configuration (blockchains.meta.indexer)", chainID)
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

// canonicalRuntimeConfig returns the env-loaded runtime configuration. Runtime
// construction applies audited safe defaults to zero fields and rejects unsafe
// relationships before it performs any startup write.
func (c *evmChain) canonicalRuntimeConfig() evmruntime.Config {
	return c.cfg.CanonicalRuntime
}

// selectCanonicalTerminalVerifier resolves the operator-approved terminal
// verifier. An empty selection is refused rather than defaulting to any
// verifier: marking history terminal is a money-safety decision the v1 plan
// reserves for a mainnet ADR, and the only shipped verifier
// (provider_boundary_block) proves boundary-block availability, not index
// completeness. It must therefore be an explicit, deliberate opt-in.
func selectCanonicalTerminalVerifier(kind string, client historyevm.BoundaryBlockClient) (historyevm.TerminalVerifier, error) {
	switch strings.TrimSpace(kind) {
	case "":
		return nil, errors.New("EVM_CANONICAL_ENABLED requires an explicit EVM_CANONICAL_TERMINAL_VERIFIER; refusing to mark history terminal without an operator-approved verifier")
	case "provider_boundary_block":
		return historyevm.NewProviderBoundaryBlockVerifier(client)
	default:
		return nil, fmt.Errorf("unknown EVM_CANONICAL_TERMINAL_VERIFIER %q", kind)
	}
}

// initWalletSync builds one history source per eligible EVM chain. Built-in
// chains ride the global Etherscan V2 settings; dynamic chains must opt in
// via meta.indexer (decoded by addDynamic) and may override the base URL, the
// API key env var and the confirmation lag.
func (c *evmChain) initWalletSync(d Deps) {
	if !c.cfg.WalletSyncEnabled {
		return
	}
	c.engine = walletsync.NewEngine(d.Repos, walletsync.DefaultLimits())
	c.sources = make(map[int64]walletsync.Source)

	defaultClient := etherscan.NewClient(c.cfg.EtherscanBaseURL, c.cfg.EtherscanAPIKey, c.cfg.EtherscanRPS, nil)
	for chainID, manager := range c.registry.GetEVMManagers() {
		if manager.GetEthClient() == nil {
			continue
		}
		client := defaultClient
		confirmations := c.cfg.WalletSyncConfirmations
		if !c.builtinChainIDs[chainID] {
			im, ok := c.dynamicIndexer[chainID]
			if !ok {
				continue
			}
			if im.Confirmations > 0 {
				confirmations = im.Confirmations
			}
			key := c.cfg.EtherscanAPIKey
			baseURL := c.cfg.EtherscanBaseURL
			if im.APIKeyEnv != "" {
				key = os.Getenv(im.APIKeyEnv)
			}
			if im.BaseURL != "" {
				baseURL = im.BaseURL
			}
			rps := c.cfg.EtherscanRPS
			if im.RPS > 0 {
				rps = im.RPS
			}
			// Both profile-v1 and testnet legacy dynamic chains use the
			// DNS-rebinding-resistant transport. Built-in clients retain their
			// historical transport behavior.
			client = etherscan.NewClient(
				baseURL, key, rps, httpclient.NewRestrictedTransport(im.AllowPrivate),
			)
		}

		mgr := manager
		c.sources[chainID] = evm_sync.NewSource(
			chainID,
			mgr.GetBlockchainID(),
			func() ([]string, error) { return evmWalletAddresses(mgr) },
			func(ctx context.Context) (uint64, error) { return mgr.GetEthClient().LatestBlockNumber(ctx) },
			client,
			d.Repos,
			evm_sync.Config{
				Confirmations: confirmations,
				PageSize:      c.cfg.EtherscanPageSize,
				MaxPages:      c.cfg.EtherscanMaxPages,
			},
		)
	}
}

// evmWalletAddresses lists the manager's wallets in ledger form (EIP-55
// checksummed), the exact strings the block scanner writes to the ledger.
func evmWalletAddresses(manager registry.EVMWalletManager) ([]string, error) {
	wallets, err := manager.GetWallets(false)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(wallets))
	for _, w := range wallets {
		if w.GetAddress() == nil {
			continue
		}
		out = append(out, w.GetAddress().String())
	}
	return out, nil
}

// scheduleBackfill launches the one-time history download for a freshly
// created wallet. Best-effort by design: on any failure the recurring sync
// task still picks the wallet up on its next cycle.
func (c *evmChain) scheduleBackfill(chainID int64, address string) {
	source, ok := c.sources[chainID]
	if !ok {
		return
	}
	task := c.deps.TaskFactory.CreateWalletBackfillTask(source, c.engine, address, 10*time.Minute)
	if err := tasks.Schedule(c.deps.Scheduler, task); err != nil {
		applog.L().Warn("failed to schedule wallet backfill", "chain_id", chainID, "address", address, "err", err)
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
	// The scanner's internal-transaction enrichment goes through the same
	// Etherscan V2 API as the wallet history sync; pinning chainID here also
	// makes testnet mode stop querying the mainnet endpoint (a V1 leftover).
	etherscanClient := etherscan.NewClient(c.cfg.EtherscanBaseURL, c.cfg.EtherscanAPIKey, c.cfg.EtherscanRPS, nil)
	ethClient := ethereum.NewEthereum(rpcClient, ethereum.NewEtherscanInternalTxProvider(etherscanClient, chainID), chainID)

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
	bscClient := ethereum.NewEthereum(rpcClient, nil, chainID)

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

// Compile-time proof that evmChain satisfies the optional composition
// interfaces. They are discovered by type assertion, so a signature drift would
// silently stop the runtime from being provisioned or its hook from being
// attached — these assertions turn that into a build failure instead.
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
)
