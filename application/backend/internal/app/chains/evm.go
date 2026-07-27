package chains

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	"fiatless/internal/applog"
	"fiatless/internal/chainsync/evm/provisioning"
	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/evmoutbound"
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
	_, sweepEnabled, err := c.cfg.Sweep.resolve()
	if err != nil {
		return false, fmt.Errorf("resolve EVM sweep configuration: %w", err)
	}
	if sweepEnabled {
		// Planning, signing, broadcast, recovery, reconciliation and native
		// canonical settlement are implemented and proven. Sweeping still stays
		// closed because an orphaned settled sweep has no reorg contract yet:
		// its postings would not be reversed and its accounts would not be
		// fenced. ERC-20 gas-top-up settlement is likewise unbuilt.
		return false, errors.New("EVM sweeping cannot be enabled before its ERC-20 settlement and task composition gates are implemented")
	}
	c.deps = d
	c.registry = registry.NewRegistry()
	c.builtinChainIDs = make(map[int64]bool)
	c.dynamicIndexer = make(map[int64]evmIndexerMeta)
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
	return validateCanonicalEVMTasks(c.bundle.NetworkIDs(), c.withdrawalWorker != nil, provided)
}

func validateCanonicalEVMTasks(networkIDs []uuid.UUID, outbound bool, provided []tasks.Task) error {
	expected := make(map[string]struct{}, len(networkIDs)*3+5)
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
	// Mainnet outbound is refused OUTRIGHT until the consolidation lane exists
	// (A2 in docs/V1-DEFINITION-OF-DONE.md). Withdrawals spend only the
	// treasury and deposits land on per-index addresses, so with sweeping
	// itself refused above, every payout eventually fails as insufficient
	// funds while customer deposits sit unspendable — Bitcoin's exact
	// argument, applied here. Deposit-only mainnet is allowed. This refusal
	// is removed in the same commit that composes the EVM sweep lane.
	if err := refuseMainnetEVMOutboundWithoutSweep(outboundEnabled, c.cfg.Mode); err != nil {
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
	c.bundle = bundle
	c.withdrawalWorker = withdrawalWorker

	applog.L().Info("canonical EVM runtime provisioned", "networks", len(networks))
	return nil
}

// refuseMainnetEVMOutboundWithoutSweep is the A0 containment refusal
// (docs/V1-DEFINITION-OF-DONE.md). It fires whenever mainnet EVM enables the
// withdrawal lane, because the consolidation lane that would refill the
// treasury is not composed and EVM_SWEEP_ENABLED is itself refused. It is
// removed in the same commit that lands A2.
func refuseMainnetEVMOutboundWithoutSweep(outboundEnabled bool, mode config.Mode) error {
	if outboundEnabled && mode == config.ModeMainnet {
		return errors.New(
			"EVM_OUTBOUND_ENABLED=true is refused on mainnet: no consolidation lane funds " +
				"the treasury withdrawals spend from (EVM_SWEEP_ENABLED is itself refused " +
				"pending its ERC-20 settlement and reorg contract); mainnet EVM runs " +
				"deposit-only until the A2 items in docs/V1-DEFINITION-OF-DONE.md land")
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
// provisioned canonical runtime. EVM sweeping remains deliberately absent.
func (c *evmChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil || !c.bundle.Ready() {
		return nil
	}
	networkIDs := c.bundle.NetworkIDs()
	capabilities := make([]repositories.RuntimeAssetCapability, 0, len(networkIDs)*2)
	for _, networkID := range networkIDs {
		for _, standard := range []models.AssetStandard{
			models.AssetStandardNative,
			models.AssetStandardEVMERC20,
		} {
			capabilities = append(capabilities, repositories.RuntimeAssetCapability{
				NetworkID:         networkID,
				Standard:          standard,
				DepositEnabled:    true,
				WithdrawalEnabled: c.withdrawalWorker != nil,
				SweepEnabled:      false,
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
