package chains

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	eth_client "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/client"
	"github.com/devforth/fiatless/application/backend/internal/builtins"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/provisioning"
	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	chainprovisioning "github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	depositreaders "github.com/devforth/fiatless/application/backend/internal/depositrecon/readers"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/registry"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
	evmtokenmeta "github.com/devforth/fiatless/application/backend/internal/tokenmeta/evm"
	"github.com/devforth/fiatless/application/backend/internal/treasuryreaders"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
	evm_wallet "github.com/devforth/fiatless/application/backend/internal/wallets/evm"
)

// How long a node has to answer its chain id at a start.
const nodeAdmissionTimeout = 15 * time.Second

var errNoEVMNetworkRemains = errors.New(
	"no EVM network remains to compose; each one left out is reported with its reason")

type evmConfig struct {
	// No env tag: the root config owns MODE.
	Mode config.Mode

	EthereumMnemonic   string  `env:"ETHEREUM_WALLET_MNEMONIC"`
	EthereumPassphrase string  `env:"ETHEREUM_WALLET_PASSPHRASE"`
	EthereumNodeUrl    string  `env:"ETHEREUM_NODE_URL"`
	EthereumRPS        float64 `env:"ETHEREUM_RPS, default=10"`

	BSCMnemonic   string  `env:"BSC_WALLET_MNEMONIC"`
	BSCPassphrase string  `env:"BSC_WALLET_PASSPHRASE"`
	BSCNodeUrl    string  `env:"BSC_NODE_URL"`
	BSCRPS        float64 `env:"BSC_RPS, default=10"`

	CanonicalRuntime evmruntime.Config

	Outbound evmOutboundConfig

	Sweep evmSweepConfig
}

// The scanner reads traces as they arrive only through this: a trace answer has no gas-bounded size.
var _ chainevm.StreamRPC = (*eth_client.EthereumClient)(nil)

type evmChain struct {
	cfg      evmConfig
	registry *registry.Registry
	deps     Deps

	// Raw client: the manager's wrapped client hides the chainevm.RPC capability the runtime needs.
	canonicalRPC     map[int64]*eth_client.EthereumClient
	bundle           *evmruntime.Bundle
	withdrawalWorker *evmoutbound.Worker
	// The payout lane's sweep instance, under deposit keys alone, and the planner that queues its rows.
	sweepWorker  *evmoutbound.Worker
	sweepPlanner *sweeps.Planner
	// The bundle's reorg depth, set before buildSweepLane: nonce evidence counts only below it.
	sweepReorgDepth uint64
	// The networks with a fee policy: one without pays nothing. Those without, by chain id, with why.
	pricedNetworkIDs map[uuid.UUID]struct{}
	unpriced         map[int64]error
	// The networks the sweep worker took, not the bundle's: a skipped network must not advertise consolidation.
	sweepNetworkIDs map[uuid.UUID]struct{}
	// The networks it skipped, by chain id, with why.
	sweepSkipped map[int64]error
	// The bundle's OP-stack networks: their lanes hold the L1 data fee too.
	opStackNetworks map[uuid.UUID]bool

	sweepAssetKeys map[uuid.UUID]func() []string

	// Networks, or payouts and sweeping, left out of this process, with why.
	networkFailures []error
	// Networks whose bound treasury is not their seed's: scanned, with no address, payout or sweep.
	halts map[uuid.UUID]chainprovisioning.TreasuryHalt
}

func (c *evmChain) Name() string { return "EVM (Ethereum/BSC)" }

// Composition closes a chain it leaves out and every attempt's copy, so neither holds a connection.
func (c *evmChain) Close() error {
	for _, node := range c.canonicalRPC {
		node.Close()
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
	gaps := make([]string, 0, len(traceless))
	for _, networkID := range traceless {
		gaps = append(gaps, fmt.Sprintf("network eip155:%d: %s, so its scanner commits no block with transactions: %s (%s)",
			chainIDs[networkID], chainevm.NoTraceCall, chainevm.PlanAdvice, chainevm.NodeNoTraceMethod))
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
	var ids []uuid.UUID
	for _, spec := range c.specs() {
		ids = append(ids, spec.blockchainID)
	}
	return ids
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

func (c *evmChain) DepositAddressSources() (map[uuid.UUID]repositories.DepositAddressSource, error) {
	managers := c.registry.GetEVMManagers()
	sources := make(map[uuid.UUID]repositories.DepositAddressSource, len(managers))
	for _, manager := range managers {
		derived, ok := manager.(*evm_wallet.WalletManager)
		if !ok {
			return nil, fmt.Errorf("EVM manager for blockchain %s cannot create deposit wallets", manager.GetBlockchainID())
		}
		networkID := manager.GetBlockchainID()
		if _, duplicate := sources[networkID]; duplicate {
			return nil, fmt.Errorf("two EVM managers for blockchain %s", networkID)
		}
		sources[networkID] = repositories.DepositAddressSource{
			AddressType: "evm_hex",
			Create: func(ctx context.Context, tx *gorm.DB, id uuid.UUID) (string, error) {
				wallet, err := derived.CreateWallet(ctx, tx, id)
				if err != nil {
					return "", err
				}
				return wallet.GetAddress().String(), nil
			},
		}
	}
	return sources, nil
}

func (c *evmChain) Init(d Deps) (bool, error) {
	if err := c.ApplyProcessMode(d.Mode); err != nil {
		return false, err
	}
	c.deps = d
	c.registry = registry.NewRegistry()
	c.canonicalRPC = make(map[int64]*eth_client.EthereumClient)
	c.halts = nil

	added, misnamed := c.addedNetworks()
	for _, err := range misnamed {
		c.leaveOut(err)
	}
	var specs []evmSpec
	switch {
	case c.cfg.EthereumMnemonic == "":
	case c.cfg.EthereumNodeUrl == "" && len(added) > 0:
		// Their seed is Ethereum's, so it alone does not ask for Ethereum.
		applog.L().Warn("Ethereum is off: " + ethereumNodeSetting + " is not set, and its seed serves the added networks")
	default:
		specs = append(specs, c.ethereumSpec())
	}
	if c.cfg.BSCMnemonic != "" {
		specs = append(specs, c.bscSpec())
	}
	// Every step of a network is its own (node, key, custody), so a failure leaves out only it.
	for _, spec := range append(specs, added...) {
		if err := c.addNetwork(d, spec); err != nil {
			c.dropNetwork(spec.chainID, err)
		}
	}
	return c.registry.HasEVMManagers(), nil
}

// Leaves one network out of this process and reports it; the others compose without it.
func (c *evmChain) dropNetwork(chainID int64, err error) {
	c.leaveOut(&NetworkLeftOut{Network: c.networkID(chainID), Err: fmt.Errorf("network eip155:%d: %w", chainID, err)})
	// Every consumer reads the registry, so this is what takes the network out.
	c.registry.RemoveEVMManager(chainID)
	delete(c.halts, c.networkID(chainID))
}

func (c *evmChain) leaveOut(err error) {
	c.networkFailures = append(c.networkFailures, err)
	applog.L().Error("EVM network left out; the others continue", "error", err)
}

// A built-in's id is fixed per mode; an added network's derives from its chain ID.
func (c *evmChain) networkID(chainID int64) uuid.UUID {
	switch chainID {
	case getEVMChainID(c.ethNetwork()):
		return chainids.GetEthereumBlockchainID(c.ethNetwork())
	case getBSCChainID(c.bscNetwork()):
		return chainids.GetBSCBlockchainID(c.bscNetwork())
	}
	return chainids.DeriveBlockchainID(fmt.Sprintf("evm-%d", chainID))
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
		out = append(out, evmWithdrawalTasks("", c.withdrawalWorker, c.cfg.Outbound.PollInterval)...)
	}
	return append(out, c.sweepTasks()...)
}

func (c *evmChain) Provision(ctx context.Context) error {
	networks, err := c.canonicalNetworks()
	if err != nil {
		return err
	}
	if err := provisioning.SeedEVMCanonical(
		ctx, c.deps.DB, c.canonicalSeedNetworks(), c.cfg.CanonicalRuntime.Owner); err != nil {
		return fmt.Errorf("seed canonical EVM config: %w", err)
	}
	bundle, networks, err := c.provisionBundle(ctx, networks)
	if err != nil {
		return err
	}
	c.opStackNetworks = bundle.OPStackNetworks()
	c.sweepReorgDepth = bundle.MaxReorgDepth()
	// A network without a fee policy keeps its deposits: only its payouts and sweeps, priced by it, stay off.
	policies, unpriced, err := c.feePolicies(ctx)
	if err != nil {
		return err
	}
	c.unpriced = unpriced
	sweepWorker, sweepPlanner, sweepNetworkIDs, err := c.buildSweepLane(ctx, policies)
	if err != nil {
		return fmt.Errorf("compose canonical EVM sweep lane: %w", err)
	}
	var withdrawalWorker *evmoutbound.Worker
	if c.cfg.Outbound.Enabled {
		worker, workerErr := c.buildWithdrawalWorker(policies, bundle.MaxReorgDepth())
		if workerErr != nil {
			return fmt.Errorf("compose canonical EVM withdrawal worker: %w", workerErr)
		}
		withdrawalWorker = worker
	}
	c.bundle = bundle
	c.withdrawalWorker = withdrawalWorker
	c.pricedNetworkIDs = make(map[uuid.UUID]struct{}, len(policies))
	for chainID, manager := range c.registry.GetEVMManagers() {
		if _, ok := policies[chainID]; ok {
			c.pricedNetworkIDs[manager.GetBlockchainID()] = struct{}{}
		}
	}
	c.sweepWorker, c.sweepPlanner = sweepWorker, sweepPlanner
	c.sweepNetworkIDs = sweepNetworkIDs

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

// The payout lane's sweep instance over the networks it can price and key, and the planner that queues its rows.
func (c *evmChain) buildSweepLane(
	ctx context.Context,
	feePolicies map[int64]evmoutbound.NetworkPolicy,
) (*evmoutbound.Worker, *sweeps.Planner, map[uuid.UUID]struct{}, error) {
	managers := c.registry.GetEVMManagers()
	if len(managers) == 0 {
		return nil, nil, nil, nil
	}
	ids := make([]uuid.UUID, 0, len(managers))
	for _, manager := range managers {
		ids = append(ids, manager.GetBlockchainID())
	}
	swept, err := newSweptAssets(ctx, c.deps.DB, "EVM", ids...)
	if err != nil {
		return nil, nil, nil, err
	}

	networks := make(map[uuid.UUID]evmoutbound.Network, len(managers))
	families := make(map[uuid.UUID]sweeps.Family, len(managers))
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
		if _, halted := c.halts[blockchainID]; halted {
			continue
		}
		node, ok := c.canonicalRPC[chainID]
		if !ok || node == nil {
			skip(chainID, fmt.Errorf("no raw node client"))
			continue
		}
		feePolicy, ok := feePolicies[chainID]
		if !ok {
			skip(chainID, cmp.Or(c.unpriced[chainID], errNoFeePolicy))
			continue
		}
		keys, err := c.depositKeys(chainID, manager)
		if err != nil {
			skip(chainID, err)
			continue
		}
		opStack := c.opStackNetworks[blockchainID]
		networks[blockchainID] = evmoutbound.Network{
			Provider: canonicalProviderName(chainID), Node: node, DepositKeys: keys, Policy: feePolicy,
			OPStack: opStack,
		}
		families[blockchainID] = sweeps.EVMFamily{Node: node, Network: sweeps.EVMNetwork{
			BlockchainID: blockchainID, ChainID: chainID, Policy: feePolicy,
			FeePolicy: models.WithdrawalFeePolicyNormal, OPStack: opStack,
		}}
		if c.sweepAssetKeys == nil {
			c.sweepAssetKeys = make(map[uuid.UUID]func() []string, 4)
		}
		c.sweepAssetKeys[blockchainID] = func() []string { return swept.of(blockchainID) }
	}

	// No lane rather than one that sweeps nothing and reports success; deposits and payouts run, each skip is named.
	if len(networks) == 0 {
		return nil, nil, nil, nil
	}
	store, err := evmoutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, nil, nil, err
	}
	owner := cmp.Or(c.cfg.CanonicalRuntime.Owner, "fiatless-evm") + "-sweep"
	worker, err := evmoutbound.NewWorkerWithConfig(store, evmoutbound.WorkerConfig{
		Owner: owner, LeaseDuration: evmOutboundLeaseDuration,
		ObservationTimeout: evmOutboundObservationTimeout, BroadcastTimeout: evmOutboundBroadcastTimeout,
		RetryDelay: evmOutboundRetryDelay, ReorgDepth: c.sweepReorgDepth, Sweeps: true,
	}, networks)
	if err != nil {
		return nil, nil, nil, err
	}
	planner, err := sweeps.NewPlanner(c.deps.DB, swept.refresh, owner+"-planner", families)
	if err != nil {
		return nil, nil, nil, err
	}
	composed := make(map[uuid.UUID]struct{}, len(networks))
	for id := range networks {
		composed[id] = struct{}{}
	}
	return worker, planner, composed, nil
}

// The sweep lane signs with them; the payout lane checks a gas top-up's destination by them.
func (c *evmChain) depositKeys(chainID int64, manager registry.EVMWalletManager) (*evmoutbound.DepositKeys, error) {
	seed := c.ethereumSeed()
	if isBSC(chainID) {
		seed = c.bscSeed()
	}
	if seed.mnemonic == "" {
		return nil, errors.New("no configured signer mnemonic")
	}
	keys, err := evmoutbound.NewDepositKeys(manager, wallet.NewBIP44KeyGenerator(seed.mnemonic, seed.passphrase),
		wallet.EthereumCoinType)
	if err != nil {
		return nil, fmt.Errorf("compose sweep signer: %w", err)
	}
	return keys, nil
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
		if _, halted := c.halts[manager.GetBlockchainID()]; halted {
			continue
		}
		policy, priced := policies[chainID]
		if !priced {
			continue
		}
		node, ok := c.canonicalRPC[chainID]
		if !ok || node == nil {
			return nil, fmt.Errorf("canonical EVM chain %d has no raw node client", chainID)
		}
		mainWallet, err := manager.GetMainWallet()
		if err != nil {
			return nil, fmt.Errorf("canonical EVM chain %d treasury signer: %w", chainID, err)
		}
		// Without keys the sweep lane skips the network, named there, so nothing plans a top-up and one is refused.
		keys, _ := c.depositKeys(chainID, manager)
		networks[manager.GetBlockchainID()] = evmoutbound.Network{
			Provider:    canonicalProviderName(chainID),
			Node:        node,
			Signer:      mainWallet,
			DepositKeys: keys,
			Policy:      policy,
			OPStack:     c.opStackNetworks[manager.GetBlockchainID()],
		}
	}
	if len(networks) == 0 {
		return nil, nil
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

// An instance's loops; the sweep instance's carry "sweep-" in their names, so both instances run side by side.
func evmWithdrawalTasks(kind string, worker *evmoutbound.Worker, poll time.Duration) []tasks.Task {
	slow, fast := tasks.Pace(cmp.Or(poll, evmOutboundPollInterval))
	broadcast, reconciliation := fast, fast
	settlement, recovery := slow, slow
	broadcastTimeout := evmOutboundLeaseDuration + evmOutboundBroadcastTimeout + 10*time.Second
	prefix := "canonical-evm-" + kind + "withdrawal-"
	return []tasks.Task{
		{Name: prefix + "broadcast", Timeout: broadcastTimeout, CycleDelay: &broadcast, Do: worker.ProcessNext},
		{Name: prefix + "settlement", Timeout: time.Minute, CycleDelay: &settlement, Do: worker.SettleNext},
		{Name: prefix + "recovery", Timeout: time.Minute, CycleDelay: &recovery, Do: worker.RecoverExpired},
		{Name: prefix + "reconciliation", Timeout: broadcastTimeout, CycleDelay: &reconciliation, Do: worker.ReconcileNext},
	}
}

func (c *evmChain) sweepTasks() []tasks.Task {
	if c.sweepWorker == nil {
		return nil
	}
	return append(evmWithdrawalTasks("sweep-", c.sweepWorker, c.cfg.Sweep.PollInterval),
		sweepPlannerTask("evm", c.sweepPlanner, c.cfg.Sweep.PollInterval))
}

func (c *evmChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil || !c.bundle.Ready() {
		return nil
	}
	networkIDs := c.bundle.NetworkIDs()
	capabilities := make([]repositories.RuntimeAssetCapability, 0, len(networkIDs)*2)
	for _, networkID := range networkIDs {
		_, sweeping := c.sweepNetworkIDs[networkID]
		_, halted := c.halts[networkID]
		_, priced := c.pricedNetworkIDs[networkID]
		for _, standard := range []models.AssetStandard{
			models.AssetStandardNative,
			models.AssetStandardEVMERC20,
		} {
			capabilities = append(capabilities, repositories.RuntimeAssetCapability{
				NetworkID:         networkID,
				Standard:          standard,
				DepositEnabled:    !halted,
				WithdrawalEnabled: c.withdrawalWorker != nil && !halted && priced,
				SweepEnabled:      c.sweepWorker != nil && sweeping,
				SweepAssetKeys:    c.sweepAssetKeys[networkID],
			})
		}
	}
	return capabilities
}

func (c *evmChain) canonicalNetworks() ([]evmruntime.Network, error) {
	managers := c.registry.GetEVMManagers()
	networks := make([]evmruntime.Network, 0, len(managers))
	// A failure leaves out that network alone.
	for chainID, manager := range managers {
		node, ok := c.canonicalRPC[chainID]
		if !ok || node == nil {
			c.dropNetwork(chainID, errors.New("no raw node client"))
			continue
		}
		networks = append(networks, evmruntime.Network{
			BlockchainID:        manager.GetBlockchainID(),
			ChainID:             chainID,
			NodeProvider:        canonicalProviderName(chainID),
			Node:                node,
			State:               node,
			ScannerPollInterval: scannerPollInterval(chainID),
			RequireTraces:       true,
			NodeCallBound:       scannerNodeCallBound(chainID),
		})
	}
	if len(networks) == 0 {
		return nil, errNoEVMNetworkRemains
	}
	return networks, nil
}

// The count a new network's first confirmation policy takes, in both modes; the stored policy governs after it.
const (
	ethereumConfirmations = 64
	// BSC's, and every network's that is not built in.
	evmConfirmations = 12
)

func (c *evmChain) canonicalSeedNetworks() []provisioning.Network {
	managers := c.registry.GetEVMManagers()
	out := make([]provisioning.Network, 0, len(managers))
	for chainID, manager := range managers {
		confirmations := int64(evmConfirmations)
		if chainID == getEVMChainID(c.ethNetwork()) {
			confirmations = ethereumConfirmations
		}
		out = append(out, provisioning.Network{
			BlockchainID:          manager.GetBlockchainID(),
			ChainID:               chainID,
			RequiredConfirmations: confirmations,
		})
	}
	return out
}

// Recorded on scanner leases and checkpoints; keep it stable per network.
func canonicalProviderName(chainID int64) string {
	switch {
	case isBSC(chainID):
		return "bsc"
	case isBuiltinEVM(chainID):
		return "ethereum"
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

// The node latency the launch checklist's Nodes section asks of BSC; other networks name the run's budget alone.
func scannerNodeCallBound(chainID int64) time.Duration {
	if isBSC(chainID) {
		return runtimeconfig.BSCNodeCallBound
	}
	return 0
}

func isBSC(chainID int64) bool {
	return chainID == getBSCChainID(models.BSCMainnet) || chainID == getBSCChainID(models.BSCTestnet)
}

func isBuiltinEVM(chainID int64) bool {
	return isBSC(chainID) ||
		chainID == getEVMChainID(models.EthereumMainnet) || chainID == getEVMChainID(models.EthereumTestnetSepolia)
}

const (
	ethereumNodeSetting = "ETHEREUM_NODE_URL"
	bscNodeSetting      = "BSC_NODE_URL"
)

// One network as its settings describe it.
type evmSpec struct {
	name          string
	chainID       int64
	blockchainID  uuid.UUID
	nodeSetting   string
	nodeURL       string
	rps           float64
	seed          seedSetting
	signerProfile string

	// An added network's alone: its name, symbol and explorer, empty when unset, its first fee limits, and why its
	// settings leave it out.
	title, symbol, explorerURL string
	fees                       *evmoutbound.NetworkPolicy
	err                        error
}

func (c *evmChain) ethereumSpec() evmSpec {
	network := c.ethNetwork()
	return evmSpec{
		name:          "ethereum",
		chainID:       getEVMChainID(network),
		blockchainID:  chainids.GetEthereumBlockchainID(network),
		nodeSetting:   ethereumNodeSetting,
		nodeURL:       c.cfg.EthereumNodeUrl,
		rps:           c.cfg.EthereumRPS,
		seed:          c.ethereumSeed(),
		signerProfile: ethereumEnvSignerProfile,
	}
}

func (c *evmChain) bscSpec() evmSpec {
	network := c.bscNetwork()
	return evmSpec{
		name:          "bsc",
		chainID:       getBSCChainID(network),
		blockchainID:  chainids.GetBSCBlockchainID(network),
		nodeSetting:   bscNodeSetting,
		nodeURL:       c.cfg.BSCNodeUrl,
		rps:           c.cfg.BSCRPS,
		seed:          c.bscSeed(),
		signerProfile: bscEnvSignerProfile,
	}
}

// Every network this process could run, configured or not.
func (c *evmChain) specs() []evmSpec {
	added, _ := c.addedNetworks()
	return append([]evmSpec{c.ethereumSpec(), c.bscSpec()}, added...)
}

// Proves the node's chain id before any row is written.
func (c *evmChain) addNetwork(d Deps, spec evmSpec) error {
	if spec.err != nil {
		return spec.err
	}
	if spec.seed.mnemonic == "" {
		return fmt.Errorf("%s needs %s, the seed of every network added by its chain id; set it and recreate the api "+
			"with the new environment", spec.nodeSetting, spec.seed.setting)
	}
	if err := spec.seed.refusal(); err != nil {
		return err
	}
	if err := nodeTransportGate(c.cfg.Mode, spec.nodeSetting, spec.nodeURL); err != nil {
		return err
	}
	rpcClient, err := eth_client.NewRestrictedEthereumClient(spec.nodeURL, spec.rps)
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
	preflightContext, cancel := context.WithTimeout(ctx, nodeAdmissionTimeout)
	err = runtimeconfig.VerifyRPCChainID(preflightContext, rpcClient, spec.chainID)
	cancel()
	if err != nil {
		// The restricted client never formats the URL, so the cause is safe to name.
		return fmt.Errorf("the node at %s failed its chain id check: %w; point %s at a reachable node of chain %d "+
			"and recreate the api with the new environment", spec.nodeSetting, err, spec.nodeSetting, spec.chainID)
	}
	generator := wallet.NewBIP44KeyGenerator(spec.seed.mnemonic, spec.seed.passphrase)
	manager := evm_wallet.NewWalletManager(generator, d.Repos, spec.blockchainID, wallet.EthereumCoinType)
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
			"see https://fiatless.devforth.io/operate/install/launch-checklist#seeds-and-keys", spec.name, err, spec.seed.setting, reviewed)
	}
	if !isBuiltinEVM(spec.chainID) {
		if err := builtins.SeedEVMNetwork(ctx, d.Repos, spec.name, spec.title, spec.symbol, spec.explorerURL,
			string(c.cfg.Mode)); err != nil {
			return fmt.Errorf("write the rows of %s: %w", spec.name, err)
		}
	}
	err = admitEVMSigner(ctx, d.DB, evmSigner{
		blockchainID: spec.blockchainID, profile: spec.signerProfile, mainAddress: mainWallet.GetAddress().String(),
		mainDerivationPath: generator.GetDerivationPath(wallet.EthereumCoinType, 0, 0, 0),
	})
	from := fmt.Sprintf("admit %s signer binding from %s and %s", spec.name, spec.seed.setting,
		spec.seed.passphraseSetting)
	halted := c.halted(spec.chainID, err, from)
	if err != nil && !halted {
		return fmt.Errorf("%s: %w", from, err)
	}
	if !halted {
		if err := manager.Init(); err != nil {
			return fmt.Errorf("initialize %s wallet manager: %w", spec.name, spec.seed.custodyRoot(err))
		}
	}
	if err := c.registry.RegisterEVMManager(spec.chainID, manager); err != nil {
		return fmt.Errorf("register %s wallet manager: %w", spec.name, err)
	}
	c.canonicalRPC[spec.chainID] = rpcClient
	keepRPC = true
	return nil
}

// Mainnet's one rule for every node, index and explorer URL: https, or plain http to a literal loopback or private
// address (publicEndpoint) with no query, where a provider puts its key. Names the setting, never the URL.
func nodeTransportGate(mode config.Mode, setting, raw string) error {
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
	if parsed.RawQuery != "" {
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
	panic(fmt.Sprintf("unknown Ethereum network %q", network))
}

func getBSCChainID(network models.BSCNetwork) int64 {
	switch network {
	case models.BSCMainnet:
		return 56
	case models.BSCTestnet:
		return 97
	}
	panic(fmt.Sprintf("unknown BSC network %q", network))
}

var (
	_ Chain                         = (*evmChain)(nil)
	_ TaskProvider                  = (*evmChain)(nil)
	_ RuntimeNetworkProvider        = (*evmChain)(nil)
	_ DepositAddressProvider        = (*evmChain)(nil)
	_ Provisioner                   = (*evmChain)(nil)
	_ PublicAssetCapabilityProvider = (*evmChain)(nil)
	_ SweepSessionOpenerProvider    = (*evmChain)(nil)
	_ TokenDescriberProvider        = (*evmChain)(nil)
	_ NetworkFailureReporter        = (*evmChain)(nil)
	_ CoverageGapReporter           = (*evmChain)(nil)
	_ SweepSkipReporter             = (*evmChain)(nil)
	_ TreasuryHaltReporter          = (*evmChain)(nil)
	_ io.Closer                     = (*evmChain)(nil)
	_ tokenReaderOpener             = (*evmChain)(nil)
)

func (c *evmChain) SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener {
	return plannerOpeners(c.sweepPlanner, "", slices.Collect(maps.Keys(c.sweepNetworkIDs))...)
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

func (c *evmChain) openTokenReader(ctx context.Context, blockchainID uuid.UUID) (tokenmeta.Describer, func(), error) {
	spec, err := c.spec(blockchainID)
	if err != nil {
		return nil, nil, err
	}
	node, err := c.dialNode(ctx, spec)
	if err != nil {
		return nil, nil, err
	}
	return evmtokenmeta.NewERC20Describer(node), node.Close, nil
}

// The network's settings, for a door to read its node by.
func (c *evmChain) spec(blockchainID uuid.UUID) (evmSpec, error) {
	for _, spec := range c.specs() {
		if spec.blockchainID == blockchainID {
			return spec, spec.err
		}
	}
	return evmSpec{}, fmt.Errorf("network %s is not an EVM network a %s process scans: the door reads the node of "+
		"Ethereum (%s), of BSC (%s) or of a network added by EVM_<chain id>_NODE_URL", blockchainID, c.cfg.Mode,
		ethereumNodeSetting, bscNodeSetting)
}

// The network's configured node, proven to serve it.
func (c *evmChain) dialNode(ctx context.Context, spec evmSpec) (*eth_client.EthereumClient, error) {
	if err := nodeTransportGate(c.cfg.Mode, spec.nodeSetting, spec.nodeURL); err != nil {
		return nil, err
	}
	node, err := eth_client.NewRestrictedEthereumClient(spec.nodeURL, spec.rps)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", spec.nodeSetting, err)
	}
	if err := runtimeconfig.VerifyRPCChainID(ctx, node, spec.chainID); err != nil {
		node.Close()
		return nil, fmt.Errorf("verify the node at %s: %w", spec.nodeSetting, err)
	}
	return node, nil
}
