package chains

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/applog"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/evm/provisioning"
	evmruntime "fiatless/internal/chainsync/evm/runtime"
	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/depositrecon"
	depositreaders "fiatless/internal/depositrecon/readers"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/tokenmeta"
	evmtokenmeta "fiatless/internal/tokenmeta/evm"
	"fiatless/internal/treasuryreaders"
	"fiatless/internal/walletallocation"
	evm_wallet "fiatless/internal/wallets/evm"
	"fiatless/pkg/blockchains/ethereum"
	eth_client "fiatless/pkg/blockchains/ethereum/utils/client"
	"fiatless/pkg/httpclient"
	"fiatless/pkg/registry"
	"fiatless/pkg/services/etherscan"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type evmConfig struct {
	// No env tag: the root config owns MODE.
	Mode config.Mode

	EthereumMnemonic   string  `env:"ETHEREUM_WALLET_MNEMONIC"`
	EthereumPassphrase string  `env:"ETHEREUM_WALLET_PASSPHRASE"`
	EthereumNodeUrl    string  `env:"ETHEREUM_NODE_URL"`
	EthereumRPS        float64 `env:"ETHEREUM_RPS, default=10"`
	// Blocks the live scanner reads ahead; unset keeps the schedule's depth. Text, so a value
	// that is not a number leaves out its own network, not every EVM network.
	EthereumScannerPrefetchDepth string `env:"ETHEREUM_SCANNER_PREFETCH_DEPTH"`
	EtherscanAPIKey              string `env:"ETHERSCAN_API_KEY"`

	BSCMnemonic             string  `env:"BSC_WALLET_MNEMONIC"`
	BSCPassphrase           string  `env:"BSC_WALLET_PASSPHRASE"`
	BSCNodeUrl              string  `env:"BSC_NODE_URL"`
	BSCRPS                  float64 `env:"BSC_RPS, default=10"`
	BSCScannerPrefetchDepth string  `env:"BSC_SCANNER_PREFETCH_DEPTH"`

	EtherscanBaseURL string  `env:"ETHERSCAN_BASE_URL, default=https://api.etherscan.io/v2/api"`
	EtherscanRPS     float64 `env:"ETHERSCAN_RPS, default=2"`

	CanonicalEnabled          bool   `env:"EVM_CANONICAL_ENABLED, default=true"`
	CanonicalTerminalVerifier string `env:"EVM_CANONICAL_TERMINAL_VERIFIER"`
	CanonicalRuntime          evmruntime.Config
	// Seeds testnet auto-provisioning only; mainnet ignores it. Text, read by decimalSetting.
	CanonicalConfirmations string `env:"EVM_CANONICAL_CONFIRMATIONS, default=12"`
	// Mainnet seeds each built-in network's policy at this depth, written by value; there is no default.
	// Text: go-envconfig would read 012 as octal and 0x40 as hex (decimalSetting).
	EthereumConfirmationsApproved string `env:"ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED"`
	BSCConfirmationsApproved      string `env:"BSC_CANONICAL_CONFIRMATIONS_APPROVED"`

	Outbound evmOutboundConfig

	Sweep evmSweepConfig
}

// APIKeyEnv names the env var holding the key; the key itself is never stored.
type evmIndexerMeta struct {
	Enabled       bool
	Provider      string
	BaseURL       string
	APIKeyEnv     string
	Confirmations int64
	RPS           float64
	AllowPrivate  bool
}

// The scanner reads traces as they arrive only through this: a trace answer has no gas-bounded size.
var _ chainevm.StreamRPC = (*eth_client.EthereumClient)(nil)

type evmChain struct {
	cfg      evmConfig
	registry *registry.Registry
	deps     Deps

	builtinChainIDs map[int64]bool
	dynamicIndexer  map[int64]evmIndexerMeta
	dynamicRuntime  map[int64]dynamicEVMRuntime
	// Composed while the network's secret was in scope; the mnemonic itself is never retained.
	dynamicSweepResolver map[int64]*registryEVMSweepSourceSignerResolver

	// Raw client: the manager's wrapped client hides the chainevm.RPC capability the runtime needs.
	canonicalRPC     map[int64]*eth_client.EthereumClient
	bundle           *evmruntime.Bundle
	withdrawalWorker *evmoutbound.Worker
	sweepWorker      *evmsweep.SweepWorker
	// The bundle's reorg depth, set before buildSweepWorker: a top-up adopts a treasury nonce only below it.
	sweepReorgDepth uint64
	// The networks the sweep worker took, not the bundle's: a skipped network must not advertise consolidation.
	sweepNetworkIDs map[uuid.UUID]struct{}
	// The networks it skipped, by chain id, with why.
	sweepSkipped map[int64]error
	// The bundle's OP-stack networks: their lanes hold the L1 data fee too.
	opStackNetworks map[uuid.UUID]bool

	sweepAssetKeys map[uuid.UUID][]string
	assetRevisions map[uuid.UUID]int64

	// Networks, or payouts and sweeping, left out of this process, with why.
	networkFailures []error

	// Each dynamic network's indexer dials through its own transport.
	indexerTransports []*http.Transport
}

func (c *evmChain) Name() string { return "EVM (Ethereum/BSC)" }

// Composition closes a chain it leaves out and every attempt's copy, so neither holds a connection.
func (c *evmChain) Close() error {
	for _, node := range c.canonicalRPC {
		node.Close()
	}
	for _, transport := range c.indexerTransports {
		transport.CloseIdleConnections()
	}
	return nil
}

func (c *evmChain) NetworkFailures() []error { return c.networkFailures }

// Asked on every /readyz: the trace method is learned at startup or at the first block with transactions.
func (c *evmChain) CoverageGaps() []string {
	if c.bundle == nil {
		return nil
	}
	traceless := c.bundle.TracelessNetworks()
	if len(traceless) == 0 {
		return nil
	}
	chainIDs := make(map[uuid.UUID]int64, len(traceless))
	for chainID, manager := range c.registry.GetEVMManagers() {
		chainIDs[manager.GetBlockchainID()] = chainID
	}
	consequence := "native value sent from contracts is not credited"
	if c.cfg.Mode == config.ModeMainnet {
		consequence = "its scanner credits nothing (" + chainevm.NodeNoTraceMethod + ")"
	}
	gaps := make([]string, 0, len(traceless))
	for _, networkID := range traceless {
		gaps = append(gaps, fmt.Sprintf(
			"network eip155:%d answers neither debug_traceBlockByNumber nor trace_block: %s",
			chainIDs[networkID], consequence))
	}
	sort.Strings(gaps)
	return gaps
}

// A skipped network sweeps nothing, every asset included, until a restart composes its lane.
func (c *evmChain) SkippedSweeps() []string {
	skipped := make([]string, 0, len(c.sweepSkipped))
	for chainID, reason := range c.sweepSkipped {
		skipped = append(skipped, fmt.Sprintf("network eip155:%d: %v", chainID, reason))
	}
	sort.Strings(skipped)
	return skipped
}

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

func (c *evmChain) DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error) {
	managers := c.registry.GetEVMManagers()
	allocators := make([]*walletallocation.ManagerAllocator, 0, len(managers))
	for _, manager := range managers {
		reserved, ok := manager.(*evm_wallet.WalletManager)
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

func (c *evmChain) Init(d Deps) (bool, error) {
	if err := c.ApplyProcessMode(d.Mode); err != nil {
		return false, err
	}
	if c.cfg.Sweep.Enabled && !c.cfg.CanonicalEnabled {
		return false, errors.New(
			"EVM_SWEEP_ENABLED=true requires EVM_CANONICAL_ENABLED=true: the sweep lane " +
				"observes confirmed balances and settles against canonical ingestion",
		)
	}
	c.deps = d
	c.registry = registry.NewRegistry()
	c.builtinChainIDs = make(map[int64]bool)
	c.dynamicIndexer = make(map[int64]evmIndexerMeta)
	c.dynamicSweepResolver = make(map[int64]*registryEVMSweepSourceSignerResolver)
	c.dynamicRuntime = make(map[int64]dynamicEVMRuntime)
	c.canonicalRPC = make(map[int64]*eth_client.EthereumClient)

	// Before any manager writes custody rows; re-checked once the dynamic networks load.
	hasConfiguredBuiltins := c.cfg.EthereumMnemonic != "" || c.cfg.BSCMnemonic != ""
	if err := requireCanonicalEVM(c.cfg.CanonicalEnabled, hasConfiguredBuiltins); err != nil {
		return false, err
	}

	// Every step of a built-in network is its own (node, key, custody), so a failure leaves out only it.
	if c.cfg.EthereumMnemonic != "" {
		if err := c.addEthereum(d); err != nil {
			c.dropNetwork(getEVMChainID(c.ethNetwork()), err)
		}
	}
	if c.cfg.BSCMnemonic != "" {
		if err := c.addBSC(d); err != nil {
			c.dropNetwork(getBSCChainID(c.bscNetwork()), err)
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

// Leaves one network out of this process and reports it; the others compose without it.
func (c *evmChain) dropNetwork(chainID int64, err error) {
	c.reportLeftOut(chainID, err)
	// Every consumer reads the registry, so this is what takes the network out.
	c.registry.RemoveEVMManager(chainID)
}

func (c *evmChain) reportLeftOut(chainID int64, err error) {
	err = &NetworkLeftOut{Network: c.networkID(chainID), Err: fmt.Errorf("network eip155:%d: %w", chainID, err)}
	c.networkFailures = append(c.networkFailures, err)
	applog.L().Error("EVM network left out; the others continue", "error", err)
}

// A built-in's id is fixed per mode; a dynamic network's derives from its chain ID, as staging derives it.
func (c *evmChain) networkID(chainID int64) uuid.UUID {
	switch chainID {
	case getEVMChainID(c.ethNetwork()):
		return constants.GetEthereumBlockchainID(c.ethNetwork())
	case getBSCChainID(c.bscNetwork()):
		return constants.GetBSCBlockchainID(c.bscNetwork())
	}
	return constants.DeriveBlockchainID(fmt.Sprintf("evm-%d", chainID))
}

func requireCanonicalEVM(canonicalEnabled, hasNetworks bool) error {
	if !hasNetworks {
		return nil
	}
	return requireCanonical("EVM", canonicalEnabled, "EVM_CANONICAL_ENABLED")
}

func (c *evmChain) Tasks() []tasks.Task {
	// Nil until Provision succeeds, so a mis-sequenced startup schedules nothing rather than half its ingestion.
	if c.bundle == nil {
		return nil
	}
	out := c.bundle.Tasks()
	if c.bundle.Ready() {
		for chainID, manager := range c.registry.GetEVMManagers() {
			networkID, node := manager.GetBlockchainID(), c.canonicalRPC[chainID]
			out = append(out, treasuryreaders.EVM(c.deps.DB, networkID, node),
				depositrecon.Task(c.deps.DB, networkID, depositreaders.EVM(c.deps.DB, networkID, node)))
		}
	}
	if c.withdrawalWorker != nil {
		out = append(out, c.withdrawalTasks()...)
	}
	if c.sweepWorker != nil {
		out = append(out, c.sweepWorker.Tasks(c.sweepTaskConfig())...)
	}
	return out
}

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
	expected := make(map[string]struct{}, len(networkIDs)*6+12)
	for _, networkID := range networkIDs {
		expected["canonical-evm-live-"+networkID.String()] = struct{}{}
		expected["canonical-evm-confirmation-"+networkID.String()] = struct{}{}
		expected["canonical-evm-watchdog-"+networkID.String()] = struct{}{}
		expected["canonical-evm-custody-evaluation-"+networkID.String()] = struct{}{}
		expected[treasuryreaders.EVMTaskName(networkID)] = struct{}{}
		expected[depositrecon.TaskName(networkID)] = struct{}{}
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

func (c *evmChain) Provision(ctx context.Context) error {
	if !c.cfg.CanonicalEnabled {
		// Init's requireCanonicalEVM is the gate; refusing here would also refuse an EVM chain with no networks.
		return nil
	}
	// Before any checkpoint, so a network without a valid payout policy is left out alone.
	chainIDs := slices.Sorted(maps.Keys(c.registry.GetEVMManagers()))
	policies, outboundEnabled, refused, err := c.cfg.Outbound.resolve(chainIDs)
	policiesUnreadable := errors.Is(err, errEVMOutboundPoliciesUnreadable)
	if policiesUnreadable {
		c.networkFailures = append(c.networkFailures, err)
		applog.L().Error("EVM deposits compose without payouts or sweeping", "error", err)
	} else if err != nil {
		return fmt.Errorf("resolve canonical EVM outbound policy: %w", err)
	}
	for _, chainID := range chainIDs {
		if reason := refused[chainID]; reason != nil {
			c.dropNetwork(chainID, reason)
		}
	}
	networks, err := c.canonicalNetworks()
	if err != nil {
		return err
	}
	// Before the first loader composes; compared with the read after the last one (pinAssetRevision).
	revisionsBefore, err := evmAllowlistRevisions(ctx, c.deps.DB, networks)
	if err != nil {
		return err
	}
	seeds, err := c.canonicalSeedNetworks()
	if err != nil {
		return err
	}
	if err := provisioning.SeedEVMCanonical(ctx, c.deps.DB, seeds, c.cfg.CanonicalRuntime.Owner); err != nil {
		return fmt.Errorf("seed canonical EVM config: %w", err)
	}
	if err := c.warnUnappliedApprovals(ctx); err != nil {
		return err
	}
	if networks, err = c.validateDynamicNativeDecimals(ctx, networks); err != nil {
		return fmt.Errorf("validate dynamic EVM native decimals: %w", err)
	}
	bundle, networks, err := c.provisionBundle(ctx, networks)
	if err != nil {
		return err
	}
	c.opStackNetworks = bundle.OPStackNetworks()
	c.sweepReorgDepth = bundle.MaxReorgDepth()
	var sweepWorker *evmsweep.SweepWorker
	var sweepNetworkIDs map[uuid.UUID]struct{}
	// Sweeping prices its transfers with these policies, so it stays off with payouts.
	if !policiesUnreadable {
		sweepWorker, sweepNetworkIDs, err = resolveEVMSweepWorker(c.buildSweepWorker(ctx, policies))
		if err != nil {
			return err
		}
	}
	var withdrawalWorker *evmoutbound.Worker
	if outboundEnabled {
		worker, workerErr := c.buildWithdrawalWorker(policies, bundle.MaxReorgDepth())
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

// A failed runtime wrote nothing, so the network it blames is left out and the rest composed again.
func (c *evmChain) provisionBundle(
	ctx context.Context, networks []evmruntime.Network,
) (*evmruntime.Bundle, []evmruntime.Network, error) {
	for {
		bundle, err := evmruntime.NewBundle(ctx, c.deps.DB, networks, c.cfg.CanonicalRuntime)
		if err != nil {
			err = fmt.Errorf("compose canonical EVM runtime: %w", err)
		} else if err = bundle.Provision(ctx); err != nil {
			err = fmt.Errorf("provision canonical EVM runtime: %w", err)
		} else {
			return bundle, networks, nil
		}
		var failed *scan.NetworkError
		if len(networks) < 2 || !errors.As(err, &failed) {
			return nil, nil, err
		}
		index := slices.IndexFunc(networks, func(network evmruntime.Network) bool {
			return network.BlockchainID == failed.BlockchainID
		})
		if index < 0 {
			return nil, nil, err
		}
		c.dropNetwork(networks[index].ChainID, err)
		networks = slices.Delete(networks, index, index+1)
	}
}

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

// Routes by network: another network's resolver could succeed with a key from the wrong mnemonic.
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

func (c *evmChain) buildSweepWorker(
	ctx context.Context,
	feePolicies map[int64]evmoutbound.NetworkPolicy,
) (*evmsweep.SweepWorker, map[uuid.UUID]struct{}, error) {
	if !c.cfg.Sweep.Enabled {
		return nil, nil, nil
	}

	managers := c.registry.GetEVMManagers()
	bindings := make(map[uuid.UUID]sweepNetworkBinding, len(managers))
	policyNetworks := make([]uuid.UUID, 0, len(managers))
	for chainID, manager := range managers {
		blockchainID := manager.GetBlockchainID()
		bindings[blockchainID] = sweepNetworkBinding{ChainID: chainID}
		policyNetworks = append(policyNetworks, blockchainID)
	}
	rows, err := loadSweepPolicyRows(c.deps.DB, policyNetworks)
	if err != nil {
		return nil, nil, err
	}
	policies, _, err := c.cfg.Sweep.resolve(
		evmSweepPolicyChain.bindSweepPolicies(rows, bindings))
	if err != nil {
		return nil, nil, fmt.Errorf("resolve EVM sweep policies: %w", err)
	}
	store, err := evmsweep.NewStore(c.deps.DB, policies)
	if err != nil {
		return nil, nil, err
	}

	resolvers := make(map[uuid.UUID]evmsweep.SourceSignerResolver, len(managers))
	networks := make([]evmsweep.SweepWorkerNetwork, 0, len(managers))
	composed := make(map[uuid.UUID]struct{}, len(managers))
	// One misconfigured network must not stop the others' lane, so it is skipped and logged at ERROR.
	skipped := make(map[int64]error, len(managers))
	c.sweepSkipped = skipped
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
		feePolicy, ok := feePolicies[chainID]
		if !ok {
			skip(chainID, errors.New(
				"no fee policy: sweeping prices its transfers with the outbound fee "+
					"model, so EVM_OUTBOUND_POLICIES_JSON must cover this chain"))
			continue
		}
		if err := refuseUnpolicedSweepAssets(c.deps.DB, blockchainID, "EVM"); err != nil {
			skip(chainID, err)
			continue
		}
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
		views, err := evmSweepPlanningViews(
			blockchainID, chainID, provider, node, feePolicy, c.opStackNetworks[blockchainID])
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
		if c.sweepAssetKeys == nil {
			c.sweepAssetKeys = make(map[uuid.UUID][]string, 4)
		}
		c.sweepAssetKeys[blockchainID] = policies.EIP155AssetKeys(chainID)
	}

	// No lane rather than one that sweeps nothing and reports success; deposits and payouts run, each skip is named.
	if len(networks) == 0 {
		return nil, nil, nil
	}

	executions, err := evmsweep.NewExecutionStore(
		c.deps.DB, policies, evmSweepSignerRouter{resolvers: resolvers})
	if err != nil {
		return nil, nil, err
	}
	config := c.sweepTaskConfig().WorkerConfig()
	config.ReorgDepth = c.sweepReorgDepth
	worker, err := evmsweep.NewSweepWorker(executions, store, config, networks)
	if err != nil {
		return nil, nil, err
	}
	return worker, composed, nil
}

// The only place the lane's schedule is derived, so Tasks and the worker bounds cannot disagree.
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

func (c *evmChain) sweepKeyMaterial(chainID int64) (string, string, uint32) {
	switch chainID {
	case getEVMChainID(models.EthereumMainnet), getEVMChainID(models.EthereumTestnetSepolia):
		return c.cfg.EthereumMnemonic, c.cfg.EthereumPassphrase, utils.EthereumCoinType
	case getBSCChainID(models.BSCMainnet), getBSCChainID(models.BSCTestnet):
		return c.cfg.BSCMnemonic, c.cfg.BSCPassphrase, utils.EthereumCoinType
	}
	return "", "", utils.EthereumCoinType
}

func evmSweepPlanningViews(
	blockchainID uuid.UUID,
	chainID int64,
	provider string,
	node *eth_client.EthereumClient,
	feePolicy evmoutbound.NetworkPolicy,
	opStack bool,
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
	if opStack {
		nativePlanning, erc20Planning = nativePlanning.OnOPStack(), erc20Planning.OnOPStack()
	}
	return evmsweep.SweepPlanningViews{
		NativeObservation: nativeObservation,
		ERC20Observation:  erc20Observation,
		NativePlanning:    nativePlanning,
		ERC20Planning:     erc20Planning,
	}, nil
}

func resolveEVMSweepWorker(
	worker *evmsweep.SweepWorker, networkIDs map[uuid.UUID]struct{}, err error,
) (*evmsweep.SweepWorker, map[uuid.UUID]struct{}, error) {
	if err != nil {
		return nil, nil, fmt.Errorf("compose canonical EVM sweep worker: %w", err)
	}
	return worker, networkIDs, nil
}

func (c *evmChain) buildWithdrawalWorker(
	policies map[int64]evmoutbound.NetworkPolicy, reorgDepth uint64,
) (*evmoutbound.Worker, error) {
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
			OPStack:  c.opStackNetworks[manager.GetBlockchainID()],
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
		ReorgDepth:         reorgDepth,
	}, networks)
}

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

func (c *evmChain) ActivationHook() walletallocation.ActivationHook {
	if c.bundle == nil {
		return nil
	}
	return c.bundle.ActivationHook()
}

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
				// The scanner adopts admissions in-process; without this every asset goes dark until a restart.
				LiveRevision:      live[networkID],
				DepositEnabled:    true,
				WithdrawalEnabled: c.withdrawalWorker != nil,
				SweepEnabled:      c.sweepWorker != nil && sweeping,
				SweepAssetKeys:    c.sweepAssetKeys[networkID],
				// The EVM claim pins its checkpoint at the newest activated revision.
				ClaimsAtNewestRevision: true,
			})
		}
	}
	return capabilities
}

func (c *evmChain) canonicalNetworks() ([]evmruntime.Network, error) {
	managers := c.registry.GetEVMManagers()
	networks := make([]evmruntime.Network, 0, len(managers))
	// Each network's own indexer key and verifier: a failure leaves out that network alone.
	for chainID, manager := range managers {
		node, ok := c.canonicalRPC[chainID]
		if !ok || node == nil {
			c.dropNetwork(chainID, errors.New("no raw node client"))
			continue
		}
		prefetchDepth, err := c.scannerPrefetchDepth(chainID)
		if err != nil {
			c.dropNetwork(chainID, err)
			continue
		}
		var history historyevm.Client = historyevm.NoIndexer{}
		var boundary historyevm.BoundaryBlockClient
		// Only provider_boundary_block asks an indexer; any other choice is named by the verifier's own refusal.
		if strings.TrimSpace(c.cfg.CanonicalTerminalVerifier) == historyevm.TerminalVerifierProviderBoundaryBlock {
			client, err := c.canonicalEtherscanClient(chainID)
			if err != nil && c.cfg.Mode == config.ModeMainnet {
				// The deciding refusal: a key would not let mainnet complete a wallet's history.
				err = errors.New("EVM_CANONICAL_TERMINAL_VERIFIER=provider_boundary_block cannot complete a mainnet " +
					"wallet's history, with or without ETHERSCAN_API_KEY: set EVM_CANONICAL_TERMINAL_VERIFIER=node_state " +
					"and recreate the api with the new environment")
			}
			if err != nil {
				c.dropNetwork(chainID, err)
				continue
			}
			history, boundary = client, client
		}
		verifier, err := selectCanonicalTerminalVerifier(
			c.cfg.CanonicalTerminalVerifier, boundary, node, c.deps.DB, c.cfg.Mode)
		if err != nil {
			c.dropNetwork(chainID, err)
			continue
		}
		if c.cfg.Mode == config.ModeMainnet && c.builtinChainIDs[chainID] {
			if _, _, err := c.approvedConfirmations(chainID); err != nil {
				c.dropNetwork(chainID, err)
				continue
			}
		}
		networks = append(networks, evmruntime.Network{
			BlockchainID:        manager.GetBlockchainID(),
			ChainID:             chainID,
			NodeProvider:        c.canonicalProviderName(chainID),
			Node:                node,
			History:             history,
			TerminalVerifier:    verifier,
			PrefetchDepth:       prefetchDepth,
			ScannerPollInterval: scannerPollInterval(chainID),
			RequireTraces:       c.cfg.Mode == config.ModeMainnet,
			NodeCallBound:       scannerNodeCallBound(chainID),
		})
	}
	if len(networks) == 0 {
		return nil, errNoEVMNetworkRemains
	}
	return networks, nil
}

func (c *evmChain) canonicalSeedNetworks() ([]provisioning.Network, error) {
	managers := c.registry.GetEVMManagers()
	out := make([]provisioning.Network, 0, len(managers))
	for chainID, manager := range managers {
		var confirmations int64
		var err error
		if c.cfg.Mode == config.ModeMainnet {
			// A dynamic network's mainnet rows stay an operator's SQL step.
			if !c.builtinChainIDs[chainID] {
				continue
			}
			if _, confirmations, err = c.approvedConfirmations(chainID); err != nil {
				continue
			}
		} else if confirmations, err = c.testnetConfirmations(); err != nil {
			return nil, err
		}
		decimals := 18
		if dynamic, ok := c.dynamicRuntime[chainID]; ok {
			decimals = dynamic.nativeDecimals
		}
		out = append(out, provisioning.Network{
			BlockchainID:          manager.GetBlockchainID(),
			ChainID:               chainID,
			NativeDecimals:        decimals,
			RequiredConfirmations: confirmations,
		})
	}
	return out, nil
}

// The console door's ceiling (routes/blockchains.MaxRequiredConfirmations): past it a count is a typo.
const maxConfirmationCount = 1000

// Every testnet network's first policy, built-in and dynamic alike.
func (c *evmChain) testnetConfirmations() (int64, error) {
	depth, err := decimalSetting("EVM_CANONICAL_CONFIRMATIONS", c.cfg.CanonicalConfirmations)
	if err != nil {
		return 0, err
	}
	if depth < 1 || depth > maxConfirmationCount {
		return 0, fmt.Errorf("EVM_CANONICAL_CONFIRMATIONS is outside 1..%d: write the block count testnet seeds "+
			"each EVM network's policy at (12 unless set) and recreate the api with the new environment",
			maxConfirmationCount)
	}
	return depth, nil
}

// Mainnet seeds a built-in network's immutable policy at this depth. A floor, not a default: below it a count
// confirms blocks well short of the chain's finality.
func (c *evmChain) approvedConfirmations(chainID int64) (string, int64, error) {
	name, setting, written, floor := "Ethereum", "ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED",
		c.cfg.EthereumConfirmationsApproved, int64(64)
	finality := "Ethereum finalizes a block about two epochs (64 slots) after it"
	if chainID == getBSCChainID(models.BSCMainnet) {
		name, setting, written, floor = "BSC", "BSC_CANONICAL_CONFIRMATIONS_APPROVED", c.cfg.BSCConfirmationsApproved, 3
		finality = "BSC's fast finality finalizes a block once its child is justified, which the grandchild's votes prove"
	}
	if written == "" {
		return setting, 0, fmt.Errorf(
			"mainnet seeds %s's immutable confirmation policy only at a depth an operator approved: set %s to "+
				"the block count to require, at least %d (%s), and recreate the api with the new environment; see "+
				"docs/runbooks/mainnet-launch-checklist.md",
			name, setting, floor, finality)
	}
	approved, err := decimalSetting(setting, written)
	if err != nil {
		return setting, 0, err
	}
	if approved < floor {
		return setting, 0, fmt.Errorf("%s is below %d: %s, so mainnet may not call a shallower block confirmed; "+
			"approve at least %d and recreate the api with the new environment", setting, floor, finality, floor)
	}
	if approved > maxConfirmationCount {
		return setting, 0, fmt.Errorf("%s is above %d, the most the console accepts for a confirmation count: "+
			"approve a block count from %d to %d and recreate the api with the new environment", setting,
			maxConfirmationCount, floor, maxConfirmationCount)
	}
	return setting, approved, nil
}

// Base 10 as written: go-envconfig's base-0 parse would seed 012 as 10 and 0x40 as 64.
var plainDecimal = regexp.MustCompile(`^(0|-?[1-9][0-9]*)$`)

// Past int64 a count reads as the nearest int64, which every caller's range refuses, naming it as written.
func decimalSetting(setting, written string) (int64, error) {
	if !plainDecimal.MatchString(written) {
		return 0, fmt.Errorf("%s is not a plain decimal number: write the block count in decimal digits, "+
			"with no leading zero, plus sign, prefix or space, and recreate the api with the new environment", setting)
	}
	value, _ := strconv.ParseInt(written, 10, 64)
	return value, nil
}

// Seeding never rewrites a stored policy, so an approval changed after the first start governs nothing.
func (c *evmChain) warnUnappliedApprovals(ctx context.Context) error {
	if c.cfg.Mode != config.ModeMainnet {
		return nil
	}
	for chainID, manager := range c.registry.GetEVMManagers() {
		if !c.builtinChainIDs[chainID] {
			continue
		}
		setting, approved, err := c.approvedConfirmations(chainID)
		if err != nil {
			continue
		}
		if err := warnUnappliedDepth(ctx, c.deps.DB, manager.GetBlockchainID(), fmt.Sprintf("eip155:%d", chainID),
			setting, approved, "Set the approval to the stored count, or rotate the policy head as "+
				"docs/runbooks/canonical-evm-runtime-provisioning.md, section 4 describes"); err != nil {
			return err
		}
	}
	return nil
}

// One WARN per process: its composition retries provision fresh chain copies on the startup's database handle.
var warnedDepths sync.Map

type unappliedDepth struct {
	db                 *gorm.DB
	network            string
	configured, stored int64
}

// A count head that differs from the configured depth is named, never refused: the stored policy governs.
func warnUnappliedDepth(
	ctx context.Context, db *gorm.DB, networkID uuid.UUID, network, setting string, configured int64, next string,
) error {
	var stored []int64
	if err := db.WithContext(ctx).Raw(`
		SELECT policy.required_confirmation_count
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy
		    ON policy.id = head.policy_id AND policy.version = head.policy_version
		 WHERE head.blockchain_id = ? AND policy.mode = ?`,
		networkID, string(models.ConfirmationPolicyModeCount)).Scan(&stored).Error; err != nil {
		return fmt.Errorf("read the confirmation policy of network %s: %w", network, err)
	}
	if len(stored) != 1 || stored[0] == configured {
		return nil
	}
	if _, warned := warnedDepths.LoadOrStore(unappliedDepth{db, network, configured, stored[0]}, true); warned {
		return nil
	}
	applog.L().Warn("the stored confirmation policy governs this network, not its approval: a policy is "+
		"written once, so a changed approval does nothing. "+next,
		"network", network, "setting", setting, "approved", configured, "stored", stored[0])
	return nil
}

// Recorded on scanner leases and checkpoints; keep it stable per network.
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

// BSC's backlog per poll must stay under its count; every other network keeps the schedule's poll.
func scannerPollInterval(chainID int64) time.Duration {
	if isBSC(chainID) {
		return runtimeconfig.BSCScannerPollInterval
	}
	return 0
}

// The node latency mainnet-launch-checklist.md section 1 asks of BSC; other networks name the run's budget alone.
func scannerNodeCallBound(chainID int64) time.Duration {
	if isBSC(chainID) {
		return runtimeconfig.BSCNodeCallBound
	}
	return 0
}

func isBSC(chainID int64) bool {
	return chainID == getBSCChainID(models.BSCMainnet) || chainID == getBSCChainID(models.BSCTestnet)
}

// Dynamic chain IDs never collide with the built-ins (IsReservedBuiltinEVMChainID).
func (c *evmChain) scannerPrefetchDepth(chainID int64) (int, error) {
	if dynamic, ok := c.dynamicRuntime[chainID]; ok {
		return dynamic.prefetchDepth, nil
	}
	name, value := "", ""
	switch chainID {
	case getEVMChainID(models.EthereumMainnet), getEVMChainID(models.EthereumTestnetSepolia):
		name, value = "ETHEREUM_SCANNER_PREFETCH_DEPTH", c.cfg.EthereumScannerPrefetchDepth
	case getBSCChainID(models.BSCMainnet), getBSCChainID(models.BSCTestnet):
		name, value = "BSC_SCANNER_PREFETCH_DEPTH", c.cfg.BSCScannerPrefetchDepth
	}
	if value == "" {
		return 0, nil
	}
	depth, err := strconv.Atoi(value)
	if err != nil || depth < 0 || depth > runtimeconfig.MaximumLivePrefetchDepth {
		return 0, fmt.Errorf("%s is not a whole number from 0 to %d: write the scanner's prefetch depth and recreate "+
			"the api with the new environment", name, runtimeconfig.MaximumLivePrefetchDepth)
	}
	return depth, nil
}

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
	// The client sends the key in every request's query.
	if err := nodeTransportGate(c.cfg.Mode, "ETHERSCAN_BASE_URL", baseURL, true); err != nil {
		return nil, err
	}
	if dynamic {
		transport := httpclient.NewRestrictedTransport(allowPrivate)
		c.indexerTransports = append(c.indexerTransports, transport)
		return etherscan.NewClient(baseURL, apiKey, rps, transport), nil
	}
	return etherscan.NewClient(baseURL, apiKey, rps, nil), nil
}

func selectCanonicalTerminalVerifier(
	kind string, client historyevm.BoundaryBlockClient, node historyevm.NodeStateReader,
	db *gorm.DB, mode config.Mode,
) (historyevm.TerminalVerifier, error) {
	switch strings.TrimSpace(kind) {
	case "":
		return nil, errors.New("EVM_CANONICAL_TERMINAL_VERIFIER is empty: a wallet's history is marked complete only " +
			"by a verifier an operator chose; set EVM_CANONICAL_TERMINAL_VERIFIER=node_state, as " +
			"production.env.reference does, and recreate the api with the new environment")
	case historyevm.TerminalVerifierNodeState:
		// Reads the wallet's own state from this network's node, so it certifies on mainnet too.
		return historyevm.NewNodeStateVerifier(db, node)
	case "provider_boundary_block":
		// Mainnet: nothing re-runs a completed wallet, so an unproven completion would miss a deposit forever.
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
		return nil, errors.New("EVM_CANONICAL_TERMINAL_VERIFIER names no verifier: set " +
			"EVM_CANONICAL_TERMINAL_VERIFIER=node_state, or provider_boundary_block off mainnet, and recreate the api " +
			"with the new environment")
	}
}

type builtinEVMSpec struct {
	name          string
	chainID       int64
	blockchainID  uuid.UUID
	nodeSetting   string
	nodeURL       string
	rps           float64
	seed          seedSetting
	signerProfile string
}

func (c *evmChain) addEthereum(d Deps) error {
	network := c.ethNetwork()
	return c.addBuiltinEVM(d, builtinEVMSpec{
		name:          "ethereum",
		chainID:       getEVMChainID(network),
		blockchainID:  constants.GetEthereumBlockchainID(network),
		nodeSetting:   "ETHEREUM_NODE_URL",
		nodeURL:       c.cfg.EthereumNodeUrl,
		rps:           c.cfg.EthereumRPS,
		seed:          c.ethereumSeed(),
		signerProfile: ethereumEnvSignerProfile,
	})
}

func (c *evmChain) addBSC(d Deps) error {
	network := c.bscNetwork()
	return c.addBuiltinEVM(d, builtinEVMSpec{
		name:          "bsc",
		chainID:       getBSCChainID(network),
		blockchainID:  constants.GetBSCBlockchainID(network),
		nodeSetting:   "BSC_NODE_URL",
		nodeURL:       c.cfg.BSCNodeUrl,
		rps:           c.cfg.BSCRPS,
		seed:          c.bscSeed(),
		signerProfile: bscEnvSignerProfile,
	})
}

// Proves the node's chain id before any custody row is written.
func (c *evmChain) addBuiltinEVM(d Deps, spec builtinEVMSpec) error {
	if err := spec.seed.refusal(c.cfg.Mode); err != nil {
		return err
	}
	if err := nodeTransportGate(c.cfg.Mode, spec.nodeSetting, spec.nodeURL, false); err != nil {
		return err
	}
	rpcClient, err := eth_client.NewRestrictedEthereumClient(spec.nodeURL, spec.rps, true)
	if err != nil {
		return fmt.Errorf("%s: create %s rpc client: %w; set the node's https:// URL and recreate the api with the new "+
			"environment", spec.nodeSetting, spec.name, err)
	}
	keepRPC := false
	defer func() {
		if !keepRPC {
			rpcClient.Close()
		}
	}()
	ctx := d.Context
	if ctx == nil {
		ctx = context.Background()
	}
	admissionTimeout := d.DynamicEVMAdmissionTimeout
	if admissionTimeout <= 0 {
		admissionTimeout = 15 * time.Second
	}
	preflightContext, cancel := context.WithTimeout(ctx, admissionTimeout)
	err = runtimeconfig.VerifyRPCChainID(preflightContext, rpcClient, spec.chainID)
	cancel()
	if err != nil {
		// The restricted client never formats the URL, so the cause is safe to name.
		return fmt.Errorf("the node at %s failed its chain id check: %w; point %s at a reachable node of chain %d "+
			"and recreate the api with the new environment", spec.nodeSetting, err, spec.nodeSetting, spec.chainID)
	}
	client := ethereum.NewEthereum(rpcClient, spec.chainID)

	generator := wallet.NewBIP44KeyGenerator(spec.seed.mnemonic, spec.seed.passphrase)
	manager := evm_wallet.NewWalletManager(
		generator, client, d.Repos, spec.blockchainID, utils.EthereumCoinType)
	mainWallet, err := manager.GetMainWallet()
	if err != nil {
		var bound string
		if d.DB != nil {
			// Public; a failed read only leaves it unnamed.
			d.DB.WithContext(ctx).Raw(`SELECT main_address FROM chain_signer_bindings WHERE blockchain_id = ?`,
				spec.blockchainID).Scan(&bound)
		}
		reviewed := "the reviewed seed"
		if bound != "" {
			reviewed = fmt.Sprintf("the reviewed seed, whose index-0 address is the bound treasury %q,", bound)
		}
		return fmt.Errorf("derive %s main wallet: %w: %s is not a valid seed phrase; restore %s and recreate the api "+
			"with the new environment; "+
			"see docs/runbooks/mainnet-launch-checklist.md section 2", spec.name, err, spec.seed.setting, reviewed)
	}
	if err := admitBuiltinEVMSignerBinding(
		d.Context,
		d.DB,
		c.cfg.Mode,
		spec.blockchainID,
		spec.signerProfile,
		mainWallet.GetAddress().String(),
		generator.GetDerivationPath(utils.EthereumCoinType, 0, 0, 0),
	); err != nil {
		return fmt.Errorf("admit %s signer binding from %s and %s: %w", spec.name, spec.seed.setting,
			spec.seed.passphraseSetting, err)
	}
	if err := manager.Init(); err != nil {
		return fmt.Errorf("initialize %s wallet manager: %w", spec.name, spec.seed.custodyRoot(err))
	}
	if err := c.registry.RegisterEVMManager(spec.chainID, manager); err != nil {
		return fmt.Errorf("register %s wallet manager: %w", spec.name, err)
	}
	c.canonicalRPC[spec.chainID] = rpcClient
	c.builtinChainIDs[spec.chainID] = true
	keepRPC = true
	return nil
}

// Mainnet's one rule for every node, index and explorer URL: https, or plain http to a literal loopback or private
// address (publicEndpoint) with no query, where a provider puts its key; keyInQuery is a client that adds its own
// there. Names the setting, never the URL.
func nodeTransportGate(mode config.Mode, setting, raw string, keyInQuery bool) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if mode != config.ModeMainnet || err != nil || parsed.Host == "" || parsed.Scheme == "https" {
		return nil
	}
	next := "set its https:// URL and recreate the api with the new environment"
	if strings.HasPrefix(setting, "-") {
		// A door's flag: the command, not the api, takes the new URL.
		next = "run the command again with an https:// " + setting
	}
	// First, since no private address admits it either.
	if keyInQuery || parsed.RawQuery != "" {
		return fmt.Errorf("mainnet %s must be an https:// URL: over plain http the key in its query crosses the "+
			"network in the clear, to a private address too; %s", setting, next)
	}
	if publicEndpoint(parsed.Host) {
		return fmt.Errorf("mainnet %s must be an https:// URL: plain http is allowed only to a literal loopback or "+
			"private address, since over a public network it would carry the provider key in the clear and let any "+
			"hop alter what is credited; %s", setting, next)
	}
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

var (
	_ Chain                          = (*evmChain)(nil)
	_ TaskProvider                   = (*evmChain)(nil)
	_ TaskSetValidator               = (*evmChain)(nil)
	_ RuntimeNetworkProvider         = (*evmChain)(nil)
	_ DepositWalletAllocatorProvider = (*evmChain)(nil)
	_ Provisioner                    = (*evmChain)(nil)
	_ ActivationHookProvider         = (*evmChain)(nil)
	_ PublicAssetCapabilityProvider  = (*evmChain)(nil)
	_ SweepSessionOpenerProvider     = (*evmChain)(nil)
	_ LiveRevisionProvider           = (*evmChain)(nil)
	_ TokenDescriberProvider         = (*evmChain)(nil)
	_ NetworkFailureReporter         = (*evmChain)(nil)
	_ CoverageGapReporter            = (*evmChain)(nil)
	_ SweepSkipReporter              = (*evmChain)(nil)
	_ io.Closer                      = (*evmChain)(nil)
	_ tokenReaderOpener              = (*evmChain)(nil)
)

// One worker drives every EVM network, so "sweep now" on one of them ticks them all.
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

func (c *evmChain) LiveRevisions() map[uuid.UUID]func() int64 {
	if c.bundle == nil {
		return nil
	}
	return c.bundle.LiveRevisions()
}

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

// Built-in networks only: a dynamic network's node lives in its database row and profile catalog.
func (c *evmChain) openTokenReader(ctx context.Context, blockchainID uuid.UUID) (tokenmeta.Describer, func(), error) {
	node, _, err := c.dialBuiltinNode(ctx, blockchainID)
	if err != nil {
		return nil, nil, err
	}
	return evmtokenmeta.NewERC20Describer(node), node.Close, nil
}

// The setting, URL, rate and chain ID of a built-in network's configured node.
func (c *evmChain) builtinNode(blockchainID uuid.UUID) (string, string, float64, int64) {
	if blockchainID == constants.GetBSCBlockchainID(c.bscNetwork()) {
		return "BSC_NODE_URL", c.cfg.BSCNodeUrl, c.cfg.BSCRPS, getBSCChainID(c.bscNetwork())
	}
	return "ETHEREUM_NODE_URL", c.cfg.EthereumNodeUrl, c.cfg.EthereumRPS, getEVMChainID(c.ethNetwork())
}

// The network's configured node, proven to serve it; also returns the chain ID it serves.
func (c *evmChain) dialBuiltinNode(ctx context.Context, blockchainID uuid.UUID) (*eth_client.EthereumClient, int64, error) {
	name, nodeURL, rps, chainID := c.builtinNode(blockchainID)
	if err := nodeTransportGate(c.cfg.Mode, name, nodeURL, false); err != nil {
		return nil, 0, err
	}
	node, err := eth_client.NewRestrictedEthereumClient(nodeURL, rps, true)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %w", name, err)
	}
	if err := runtimeconfig.VerifyRPCChainID(ctx, node, chainID); err != nil {
		node.Close()
		return nil, 0, fmt.Errorf("verify the node at %s: %w", name, err)
	}
	return node, chainID, nil
}
