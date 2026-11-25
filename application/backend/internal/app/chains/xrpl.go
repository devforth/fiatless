package chains

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/chainsync/provisioning"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/depositrecon"
	depositreaders "fiatless/internal/depositrecon/readers"
	"fiatless/internal/evmsweep"
	historyxrpl "fiatless/internal/historybackfill/xrpl"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"
	"fiatless/internal/wallets/xrpl"
	"fiatless/internal/xrploutbound"
	xrplwallet "fiatless/pkg/blockchains/xrpl/wallet"
	"fiatless/pkg/httpclient"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type xrplConfig struct {
	// No env tag: the root config owns MODE.
	Mode       config.Mode
	Mnemonic   string  `env:"XRPL_WALLET_MNEMONIC"`
	Passphrase string  `env:"XRPL_WALLET_PASSPHRASE"`
	NodeUrl    string  `env:"XRPL_NODE_URL"`
	RPS        float64 `env:"XRPL_RPS, default=10"`

	Canonical xrplruntime.Config

	Sweep evmsweep.XRPLSweepTaskConfig

	Outbound xrploutbound.TaskConfig
}

type xrplChain struct {
	cfg     xrplConfig
	manager *xrpl.WalletManager
	deps    Deps

	bundle           *xrplruntime.Bundle
	withdrawalWorker *xrploutbound.Worker
	reserveObserver  *xrploutbound.ReserveObserver
	// The read-only node: the reserve observer's when it runs, and always the deposit reconciliation's.
	reads       *xrploutbound.NodeRPC
	sweepWorker *evmsweep.XRPLSweepWorker

	sweepAssetKeys func() []string

	assetRevision int64

	// Set when the bound treasury is not this seed's: no address, payout or sweep, named on /readyz.
	halt *provisioning.TreasuryHalt
}

func (c *xrplChain) Provision(ctx context.Context) error {
	if c.cfg.NodeUrl == "" {
		return fmt.Errorf("canonical XRPL runtime requires XRPL_NODE_URL")
	}
	config := c.cfg.Canonical
	if config.Owner == "" {
		config.Owner = "fiatless-xrpl"
	}
	signer, err := c.signerBinding()
	if err != nil {
		return err
	}
	// Where the funds are: a halted network's reserve is the bound treasury's, not this seed's.
	treasury := signer.MainAddress
	if c.halt != nil {
		signer, treasury = nil, c.halt.Bound
	}
	// Before the first loader composes; compared with the read after the last one (pinAssetRevision).
	revisionBefore, err := newestActivatedAllowlistRevision(
		ctx, c.deps.DB, constants.GetXRPLBlockchainID(c.network()))
	if err != nil {
		return err
	}
	discovery, ledgers, err := c.historySources()
	if err != nil {
		return err
	}
	bundle, err := xrplruntime.New(c.deps.DB, chainxrpl.SourceConfig{
		URL: c.cfg.NodeUrl,
		// Rate-limited: an unlimited scanner against a shared public node gets the deployment banned.
		Client: xrplReadClient(c.cfg.RPS, xrplNodeTimeout),
	}, xrplruntime.Network{
		BlockchainID:     constants.GetXRPLBlockchainID(c.network()),
		Reference:        c.canonicalReference(),
		Signer:           signer,
		HistoryDiscovery: discovery, HistoryLedgers: ledgers,
	}, config)
	if err != nil {
		return fmt.Errorf("compose canonical XRPL runtime: %w", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		return fmt.Errorf("provision canonical XRPL runtime: %w", err)
	}
	c.bundle = bundle

	worker, err := c.buildWithdrawalWorker(bundle.NetworkID())
	if err != nil {
		return fmt.Errorf("compose XRPL withdrawal worker: %w", err)
	}
	c.withdrawalWorker = worker
	// Own client: reads here must not queue behind the scanner's.
	reads, err := xrploutbound.NewNodeRPC(c.cfg.NodeUrl, &http.Client{
		Timeout:   xrplNodeTimeout,
		Transport: httpclient.NewRateLimitedTransport(c.cfg.RPS, nil),
	})
	if err != nil {
		return fmt.Errorf("compose the XRPL read-only node: %w", err)
	}
	c.reads = reads
	// The payout lane reads the treasury itself; without it, mainnet included, a read-only observer does.
	if worker == nil {
		observer, err := c.buildReserveObserver(bundle.NetworkID(), treasury, reads)
		if err != nil {
			return fmt.Errorf("compose the XRPL treasury reserve observer: %w", err)
		}
		c.reserveObserver = observer
	}
	sweeper, err := c.buildSweepWorker(bundle.NetworkID(), bundle.ActivationHook())
	if err != nil {
		return fmt.Errorf("compose XRPL consolidation worker: %w", err)
	}
	c.sweepWorker = sweeper

	revisionAfter, err := newestActivatedAllowlistRevision(ctx, c.deps.DB, bundle.NetworkID())
	if err != nil {
		return err
	}
	pinned, err := pinAssetRevision("XRPL", revisionBefore, revisionAfter)
	if err != nil {
		return err
	}
	c.assetRevision = pinned
	return nil
}

// Own transports, not the scanner's: a backfill sharing its rate limiter lets either starve the other.
func (c *xrplChain) historySources() (historyxrpl.Discovery, historyxrpl.LedgerSource, error) {
	discovery, err := historyxrpl.NewNodeDiscovery(c.cfg.NodeUrl, xrplReadClient(c.cfg.RPS, xrplNodeTimeout))
	if err != nil {
		return nil, nil, fmt.Errorf("compose XRPL history discovery: %w", err)
	}
	ledgers, err := chainxrpl.NewSource(chainxrpl.SourceConfig{URL: c.cfg.NodeUrl,
		Client: xrplReadClient(c.cfg.RPS, xrplNodeTimeout)})
	if err != nil {
		return nil, nil, fmt.Errorf("compose XRPL history ledger source: %w", err)
	}
	return discovery, ledgers, nil
}

func (c *xrplChain) ActivationHook() walletallocation.ActivationHook {
	if c.bundle == nil {
		return nil
	}
	return c.bundle.ActivationHook()
}

func (c *xrplChain) buildWithdrawalWorker(networkID uuid.UUID) (*xrploutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled || c.halt != nil {
		return nil, nil
	}
	if c.cfg.Mode == config.ModeMainnet {
		return nil, refuseUnacceptedMainnetLane("XRPL_OUTBOUND_ENABLED", "XRPL", "testnet")
	}
	if c.manager == nil {
		return nil, errors.New("XRPL withdrawals require an initialized wallet manager")
	}
	store, err := xrploutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, err
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("load XRPL treasury wallet: %w", err)
	}
	signer, err := xrploutbound.NewKeySigner(mainWallet.SDKWallet())
	if err != nil {
		return nil, err
	}
	// A mismatch would be rejected tefBAD_AUTH only after the send was recorded.
	if address := mainWallet.GetAddress().String(); signer.Address() != address {
		return nil, fmt.Errorf(
			"XRPL treasury signer holds %s but the wallet manager derived %s",
			signer.Address(), address)
	}
	// Own client: a submit queued behind ledger reads can outlive its LastLedgerSequence.
	node, err := xrploutbound.NewNodeRPC(c.cfg.NodeUrl, &http.Client{
		Timeout:   xrplNodeTimeout,
		Transport: httpclient.NewRateLimitedTransport(c.cfg.RPS, nil),
	})
	if err != nil {
		return nil, err
	}
	return xrploutbound.NewWorker(store, node, signer, c.cfg.Outbound.WorkerConfig(networkID))
}

func (c *xrplChain) buildReserveObserver(
	networkID uuid.UUID, treasury string, node *xrploutbound.NodeRPC,
) (*xrploutbound.ReserveObserver, error) {
	store, err := xrploutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, err
	}
	return xrploutbound.NewReserveObserver(store, node, treasury, []uuid.UUID{networkID})
}

func (c *xrplChain) buildSweepWorker(
	networkID uuid.UUID, history walletallocation.ActivationHook,
) (*evmsweep.XRPLSweepWorker, error) {
	reference := c.canonicalReference()
	// Decide without the database first: a chain whose Init never ran has none.
	if !c.cfg.Sweep.Enabled || c.halt != nil {
		return nil, nil
	}
	if c.cfg.Mode == config.ModeMainnet {
		return nil, refuseUnacceptedMainnetLane("XRPL_SWEEP_ENABLED", "XRPL", "testnet")
	}
	if c.cfg.NodeUrl == "" {
		return nil, errors.New("XRPL consolidation requires XRPL_NODE_URL")
	}
	if c.deps.DB == nil {
		return nil, errors.New(
			"XRPL consolidation requires an initialized chain: set XRPL_WALLET_MNEMONIC")
	}
	if _, err := resolveXRPLSweepPolicies(c.cfg.Sweep, c.cfg.Outbound.FeeDrops); err != nil {
		return nil, fmt.Errorf("resolve XRPL consolidation configuration: %w", err)
	}
	if err := refuseUnpolicedSweepAssets(c.deps.DB, networkID, "XRPL"); err != nil {
		return nil, err
	}
	policies, err := xrplSweepPolicyChain.livePolicies(context.Background(), c.deps.DB,
		[]evmsweep.PolicyNetwork{xrplSweepPolicyChain.network(networkID, 0, reference)})
	if err != nil {
		return nil, err
	}
	c.sweepAssetKeys = func() []string { return policies.AssetKeys(networkID) }
	if history == nil {
		return nil, errors.New(
			"XRPL consolidation requires the wallet-history lane: every deposit " +
				"account stays at history_sync_status = 'pending' without it, and the " +
				"sweep claim query requires 'completed', so the lane would claim " +
				"nothing and report success")
	}

	sweepConfig := c.cfg.Sweep
	// Own transports: a balance read queued behind ledger reads quotes a plan on a stale observation.
	identitySource, err := chainxrpl.NewSource(chainxrpl.SourceConfig{
		URL: c.cfg.NodeUrl,
		Client: &http.Client{
			Timeout:   xrplNodeTimeout,
			Transport: httpclient.NewRateLimitedTransport(c.cfg.RPS, nil),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("compose the XRPL consolidation identity source: %w", err)
	}
	accountNode, err := xrploutbound.NewNodeRPC(c.cfg.NodeUrl, &http.Client{
		Timeout:   xrplNodeTimeout,
		Transport: httpclient.NewRateLimitedTransport(c.cfg.RPS, nil),
	})
	if err != nil {
		return nil, err
	}
	node, err := evmsweep.NewXRPLSweepNode(identitySource, accountNode)
	if err != nil {
		return nil, err
	}
	observation, err := evmsweep.NewXRPLObservationNetwork(
		networkID, reference, xrplSweepProviderID, node,
	)
	if err != nil {
		return nil, err
	}
	planning, err := evmsweep.NewXRPLPlanningNetwork(
		networkID, reference, xrplSweepProviderID, node, c.cfg.Outbound.FeeDrops,
	)
	if err != nil {
		return nil, err
	}
	store, err := evmsweep.NewStore(c.deps.DB, policies)
	if err != nil {
		return nil, err
	}
	resolver, err := newXRPLSweepSourceSignerResolver(
		networkID, wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase),
	)
	if err != nil {
		return nil, err
	}
	executions, err := evmsweep.NewXRPLExecutionStore(c.deps.DB, policies, resolver)
	if err != nil {
		return nil, err
	}
	// Separate broadcaster: XRPLSweepNode cannot submit, so no observation or fee path can move money.
	return evmsweep.NewXRPLSweepWorker(
		store, executions, observation, planning, accountNode,
		sweepConfig.WorkerConfig(),
	)
}

func (c *xrplChain) Tasks() []tasks.Task {
	if c.bundle == nil {
		return nil
	}
	out := c.bundle.Tasks()
	if c.withdrawalWorker != nil {
		out = append(out, c.withdrawalWorker.Tasks(c.cfg.Outbound)...)
	}
	if c.reserveObserver != nil {
		out = append(out, c.reserveObserver.Task())
	}
	if c.reads != nil {
		out = append(out, depositrecon.Task(c.deps.DB, c.bundle.NetworkID(), depositreaders.XRPL(c.reads)))
	}
	if c.sweepWorker != nil {
		out = append(out, c.sweepWorker.Tasks(c.cfg.Sweep)...)
	}
	if history := c.bundle.HistoryTask(); history != nil {
		out = append(out, *history)
	}
	return out
}

func (c *xrplChain) canonicalReference() string {
	if c.network() == models.XRPLMainnet {
		return xrplruntime.MainnetReference
	}
	return xrplruntime.TestnetReference
}

// A backstop for a socket that never answers; the caller's context is the request deadline.
const xrplNodeTimeout = 30 * time.Second

// For ledgers and account_tx pages, which run to gigabytes: a read that keeps arriving runs to its caller's
// deadline, the scanner's lease or the history attempt, and one that receives nothing for stall is stopped.
func xrplReadClient(rps float64, stall time.Duration) *http.Client {
	return &http.Client{Transport: httpclient.NewRateLimitedTransport(rps, httpclient.StallTransport{Idle: stall})}
}

func (c *xrplChain) Name() string { return "XRPL" }

func (c *xrplChain) Config() any { return &c.cfg }

func (c *xrplChain) ApplyProcessMode(mode config.Mode) error {
	return applyProcessMode(&c.cfg.Mode, mode, c.Name())
}

func (c *xrplChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{constants.GetXRPLBlockchainID(c.network())}
}

func (c *xrplChain) Init(d Deps) (bool, error) {
	if err := c.ApplyProcessMode(d.Mode); err != nil {
		return false, err
	}
	if c.cfg.Mnemonic == "" {
		return false, nil
	}
	if err := c.seed().refusal(c.cfg.Mode); err != nil {
		return false, err
	}
	c.deps = d

	if c.cfg.NodeUrl != "" {
		if err := nodeURLGate(c.cfg.Mode, "XRPL_NODE_URL", c.cfg.NodeUrl); err != nil {
			return false, err
		}
	}

	c.manager = xrpl.NewWalletManager(wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase), d.Repos, c.network())
	signer, err := c.signerBinding()
	if err != nil {
		return false, err
	}
	// Before the custody root: a seed that derives another treasury must not write a second one.
	c.halt, err = treasuryHalt(d.Context, d.DB, xrplruntime.Namespace+":"+c.canonicalReference(),
		constants.GetXRPLBlockchainID(c.network()), signer, c.seed())
	if err != nil {
		return false, err
	}
	if c.halt == nil {
		if err := c.manager.Init(); err != nil {
			return false, fmt.Errorf("initialize xrpl wallet manager: %w", c.seed().custodyRoot(err))
		}
	}
	return true, nil
}

func (c *xrplChain) DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error) {
	networkID := constants.GetXRPLBlockchainID(c.network())
	allocator, err := walletallocation.NewManagerAllocator(
		networkID,
		"xrpl_classic",
		func(ctx context.Context, id uuid.UUID) (string, error) {
			wallet, err := c.manager.CreateWalletWithID(ctx, id)
			if err != nil {
				return "", err
			}
			// One derived XRPL account per deposit wallet, no destination tag.
			return wallet.GetAddress().String(), nil
		},
	)
	if err != nil {
		return nil, err
	}
	return []*walletallocation.ManagerAllocator{allocator}, nil
}

func (c *xrplChain) ValidateTasks(provided []tasks.Task) error {
	if c.bundle == nil {
		return errors.New("canonical XRPL runtime is not provisioned")
	}
	expected := canonicalScannerTasks("xrpl", c.bundle.NetworkID().String())
	if history := c.bundle.HistoryTask(); history != nil {
		expected = append(expected, history.Name)
	}
	if c.withdrawalWorker != nil {
		expected = append(expected, c.withdrawalWorker.TaskNames(c.cfg.Outbound)...)
	}
	if c.reserveObserver != nil {
		expected = append(expected, xrploutbound.ReserveObserverTaskName)
	}
	if c.reads != nil {
		expected = append(expected, depositrecon.TaskName(c.bundle.NetworkID()))
	}
	if c.sweepWorker != nil {
		expected = append(expected, c.sweepWorker.TaskNames(c.cfg.Sweep)...)
	}
	return validateCanonicalTaskCoverage("XRPL", provided, expected)
}

func (c *xrplChain) network() models.XRPLNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.XRPLMainnet
	}
	return models.XRPLTestnet
}

func (c *xrplChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	// Zero means the pin was refused (a split process): advertise nothing.
	if c.bundle == nil || c.assetRevision == 0 {
		return nil
	}
	networkID := constants.GetXRPLBlockchainID(c.network())
	return []repositories.RuntimeAssetCapability{
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardNative,
			AllowlistRevision: c.assetRevision,
			// The scanner adopts admissions in-process; without this every asset goes dark until a restart.
			LiveRevision:      c.bundle.Revision,
			DepositEnabled:    c.halt == nil,
			WithdrawalEnabled: c.withdrawalWorker != nil,
			SweepEnabled:      c.sweepWorker != nil,
			SweepAssetKeys:    c.sweepAssetKeys,
		},
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardXRPLIssued,
			AllowlistRevision: c.assetRevision,
			LiveRevision:      c.bundle.Revision,
			// Nothing creates a trust line for a deposit wallet, so it cannot receive an IOU.
			DepositEnabled:    false,
			WithdrawalEnabled: c.withdrawalWorker != nil,
		},
	}
}

func (c *xrplChain) SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener {
	if c.sweepWorker == nil || c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]SweepSessionOpener{c.bundle.NetworkID(): c.sweepWorker}
}

func (c *xrplChain) LiveRevisions() map[uuid.UUID]func() int64 {
	if c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]func() int64{c.bundle.NetworkID(): c.bundle.Revision}
}

func (c *xrplChain) TreasuryHalts() []provisioning.TreasuryHalt { return haltList(c.halt) }

// No TokenDescriberProvider: an issued currency is an issuer plus a code, admitted at the CLI.
var (
	_ PublicAssetCapabilityProvider = (*xrplChain)(nil)
	_ ActivationHookProvider        = (*xrplChain)(nil)
	_ SweepSessionOpenerProvider    = (*xrplChain)(nil)
	_ LiveRevisionProvider          = (*xrplChain)(nil)
	_ TreasuryHaltReporter          = (*xrplChain)(nil)
)

func (c *xrplChain) signerBinding() (*provisioning.SignerBinding, error) {
	if c.manager == nil {
		return nil, errors.New("XRPL custody binding requires an initialized wallet manager")
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("derive the XRPL treasury address: %w", err)
	}
	return &provisioning.SignerBinding{
		Profile:            localSignerProfile,
		DerivationScheme:   "bip44",
		CoinType:           utils.XRPLCoinType,
		MainAddress:        mainWallet.GetAddress().String(),
		MainDerivationPath: c.manager.MainDerivationPath(),
		ChangeReason:       "initial XRPL custody binding",
	}, nil
}

const (
	// Distinct from the withdrawal lane's "xrpl-jsonrpc" so an audit can tell which lane wrote a row.
	xrplSweepProviderID = "xrpl-sweep-jsonrpc"

	// The only role: an XRPL Payment is signed by the account the money leaves, so no treasury label.
	xrplSweepSignerKeyReferenceLabel = "xrpl-sweep-source"
	xrplSweepSignerKeyVersion        = "xrpl-address-v1"
)

// RetainAmount is kept on top of the ledger reserve, which is read per account (it moves with owner_count).
func resolveXRPLSweepPolicies(config evmsweep.XRPLSweepTaskConfig, feeDrops int64) (bool, error) {
	return resolveSweepPolicies(
		config.Enabled,
		func() error {
			// Validated here as well as in NewXRPLPlanningNetwork so the failure names the setting.
			if feeDrops <= 0 {
				return errors.New(
					"XRPL_OUTBOUND_FEE_DROPS must be positive: a zero fee would quote a " +
						"consolidation as costing nothing and offer the ledger less than the " +
						"reference cost, so it would never be included",
				)
			}
			return nil
		},
	)
}

type registryXRPLSweepSourceSignerResolver struct {
	blockchainID uuid.UUID
	keyGenerator *wallet.BIPKeyGenerator
}

func newXRPLSweepSourceSignerResolver(
	blockchainID uuid.UUID,
	keyGenerator *wallet.BIPKeyGenerator,
) (evmsweep.XRPLSourceSignerResolver, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("XRPL sweep source signer requires a blockchain ID")
	}
	if nilEVMSweepResolverDependency(keyGenerator) {
		return nil, errors.New("XRPL sweep source signer requires a key generator")
	}
	return &registryXRPLSweepSourceSignerResolver{
		blockchainID: blockchainID, keyGenerator: keyGenerator,
	}, nil
}

// The derived address must equal the recorded one: the SDK signs any Account, and tefBAD_AUTH comes after the send is recorded.
func (resolver *registryXRPLSweepSourceSignerResolver) ResolveXRPLSourceSigner(
	ctx context.Context,
	identity evmsweep.SourceSignerIdentity,
) (evmsweep.ResolvedXRPLSourceSigner, error) {
	if ctx == nil {
		return evmsweep.ResolvedXRPLSourceSigner{}, errors.New("context is required")
	}
	if err := ctx.Err(); err != nil {
		return evmsweep.ResolvedXRPLSourceSigner{}, err
	}
	if !resolver.validIdentity(identity) {
		return evmsweep.ResolvedXRPLSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	key, derivationErr := resolver.keyGenerator.CreateBIP32Key(
		utils.XRPLCoinType, 0, 0, identity.WalletIndex,
	)
	if err := ctx.Err(); err != nil {
		return evmsweep.ResolvedXRPLSourceSigner{}, err
	}
	if derivationErr != nil || key == nil {
		return evmsweep.ResolvedXRPLSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	// The wallet manager's own construction: a second derivation is how two spellings of one account appear.
	signer, err := xrploutbound.NewKeySigner(xrplwallet.FromBip32Key(key))
	if err != nil {
		return evmsweep.ResolvedXRPLSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	// Compared exactly: base58check is case-significant.
	if signer.Address() != identity.SourceAddress {
		return evmsweep.ResolvedXRPLSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	// Lowercase throughout, so every component is a UUID or a number; no chain id, XRPL has none.
	reference := fmt.Sprintf(
		"local://%s/%s/%s/%s/%s/%d/%d",
		xrplSweepSignerKeyReferenceLabel,
		identity.BlockchainID,
		identity.DepositWalletID,
		identity.WalletMetaID,
		identity.WalletID,
		utils.XRPLCoinType,
		identity.WalletIndex,
	)
	resolved, err := evmsweep.NewResolvedXRPLSourceSigner(
		signer, reference, xrplSweepSignerKeyVersion,
	)
	if err != nil {
		return evmsweep.ResolvedXRPLSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	return resolved, nil
}

// Deposit-wallet role only: serving a treasury identity would hand out the treasury's key.
func (resolver *registryXRPLSweepSourceSignerResolver) validIdentity(
	identity evmsweep.SourceSignerIdentity,
) bool {
	return resolver != nil &&
		!nilEVMSweepResolverDependency(resolver.keyGenerator) &&
		identity.Role == evmsweep.SignerRoleDepositWallet &&
		identity.BlockchainID != uuid.Nil &&
		identity.BlockchainID == resolver.blockchainID &&
		identity.EVMSweepItemID != uuid.Nil &&
		identity.DepositWalletID != uuid.Nil &&
		identity.WalletID != uuid.Nil &&
		identity.WalletMetaID != uuid.Nil &&
		identity.EIP155ChainID == 0 &&
		identity.CoinType == utils.XRPLCoinType &&
		identity.WalletIndex < firstHardenedBIP32Index &&
		identity.SourceAddress != "" &&
		identity.DerivationPath != ""
}
