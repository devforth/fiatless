package chains

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	xrplruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	depositreaders "github.com/devforth/fiatless/application/backend/internal/depositrecon/readers"
	historyxrpl "github.com/devforth/fiatless/application/backend/internal/historybackfill/xrpl"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/wallets/xrpl"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"
	"github.com/devforth/fiatless/application/backend/pkg/utils"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
	"gorm.io/gorm"
)

type xrplConfig struct {
	// No env tag: the root config owns MODE.
	Mode       config.Mode
	Mnemonic   string  `env:"XRPL_WALLET_MNEMONIC"`
	Passphrase string  `env:"XRPL_WALLET_PASSPHRASE"`
	NodeUrl    string  `env:"XRPL_NODE_URL"`
	RPS        float64 `env:"XRPL_RPS, default=10"`

	Canonical xrplruntime.Config

	Sweep xrplSweepConfig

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
	reads        *xrploutbound.NodeRPC
	sweepWorker  *xrploutbound.SweepWorker
	sweepPlanner *sweeps.Planner

	sweepAssetKeys func() []string
	// Why the sweep lane was left out, named on /readyz and the network page; empty when it composed.
	sweepSkipped string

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
	discovery, ledgers, err := c.historySources()
	if err != nil {
		return err
	}
	freshness, err := c.freshness()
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
		HistoryDiscovery: discovery, HistoryLedgers: ledgers, Freshness: freshness,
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
	sweeper, planner, err := c.buildSweepLane(bundle.NetworkID(), bundle.HasHistory())
	if err != nil {
		return fmt.Errorf("compose XRPL consolidation worker: %w", err)
	}
	c.sweepWorker, c.sweepPlanner = sweeper, planner
	return nil
}

// Own transports, not the scanner's: a backfill sharing its rate limiter lets either starve the other.
// Its own client, as each history reader has: none starves another's rate limit.
func (c *xrplChain) freshness() (*historyxrpl.Freshness, error) {
	accounts, err := historyxrpl.NewNodeDiscovery(c.cfg.NodeUrl, xrplReadClient(c.cfg.RPS, xrplNodeTimeout))
	if err != nil {
		return nil, err
	}
	return historyxrpl.NewFreshness(accounts)
}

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

func (c *xrplChain) buildWithdrawalWorker(networkID uuid.UUID) (*xrploutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled || c.halt != nil {
		return nil, nil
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

func (c *xrplChain) buildSweepLane(
	networkID uuid.UUID, hasHistory bool,
) (*xrploutbound.SweepWorker, *sweeps.Planner, error) {
	reference := c.canonicalReference()
	// Decide without the database first: a chain whose Init never ran has none.
	if c.halt != nil {
		return nil, nil, nil
	}
	// Left out and named, not refused: the chain's deposits and payouts run on.
	if !hasHistory {
		c.sweepSkipped = "no wallet-history lane is composed: every deposit account stays at history_sync_status " +
			"'pending' without it and the planner plans only 'completed' ones, so the lane would sweep nothing"
		applog.L().Error("XRPL sweep lane skipped", "reason", c.sweepSkipped)
		return nil, nil, nil
	}
	if c.cfg.NodeUrl == "" {
		return nil, nil, errors.New("XRPL consolidation requires XRPL_NODE_URL")
	}
	if c.deps.DB == nil {
		return nil, nil, errors.New(
			"XRPL consolidation requires an initialized chain: set XRPL_WALLET_MNEMONIC")
	}
	// Named here: a zero fee would price a sweep as costing nothing and offer the ledger less than its reference cost.
	if c.cfg.Outbound.FeeDrops <= 0 {
		return nil, nil, errors.New("resolve XRPL consolidation configuration: XRPL_OUTBOUND_FEE_DROPS must be " +
			"positive: a zero fee would quote a consolidation as costing nothing and offer the ledger less than the " +
			"reference cost, so it would never be included")
	}
	if _, err := sweeps.XRPLMaximumFeeDrops(c.cfg.Outbound.FeeDrops); err != nil {
		return nil, nil, fmt.Errorf("resolve XRPL consolidation configuration: XRPL_OUTBOUND_FEE_DROPS: %w", err)
	}
	policies, err := xrplSweepPolicyChain.livePolicies(context.Background(), c.deps.DB,
		[]sweeps.PolicyNetwork{xrplSweepPolicyChain.network(networkID, 0, reference)})
	if err != nil {
		return nil, nil, err
	}
	c.sweepAssetKeys = func() []string { return policies.AssetKeys(networkID) }
	store, err := xrploutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, nil, err
	}
	// Own transports: a submit queued behind ledger reads can outlive its LastLedgerSequence.
	node, err := xrploutbound.NewNodeRPC(c.cfg.NodeUrl, &http.Client{
		Timeout:   xrplNodeTimeout,
		Transport: httpclient.NewRateLimitedTransport(c.cfg.RPS, nil),
	})
	if err != nil {
		return nil, nil, err
	}
	identity, err := chainxrpl.NewSource(chainxrpl.SourceConfig{URL: c.cfg.NodeUrl, Client: &http.Client{
		Timeout:   xrplNodeTimeout,
		Transport: httpclient.NewRateLimitedTransport(c.cfg.RPS, nil),
	}})
	if err != nil {
		return nil, nil, fmt.Errorf("compose the XRPL consolidation identity source: %w", err)
	}
	keys, err := xrploutbound.NewDepositKeys(wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase))
	if err != nil {
		return nil, nil, err
	}
	worker, err := xrploutbound.NewSweepWorker(store, node, keys, c.cfg.Outbound.SweepWorkerConfig(networkID))
	if err != nil {
		return nil, nil, err
	}
	planner, err := sweeps.NewPlanner(c.deps.DB, policies, xrploutbound.SweepOwner+"-planner",
		map[uuid.UUID]sweeps.Family{networkID: sweeps.XRPLFamily{
			Node:     xrplPlanningNode{network: identity, accounts: node},
			Network:  sweeps.ReferenceNetwork{BlockchainID: networkID, Reference: reference},
			FeeDrops: c.cfg.Outbound.FeeDrops,
		}})
	if err != nil {
		return nil, nil, err
	}
	return worker, planner, nil
}

func (c *xrplChain) sweepTasks() []tasks.Task {
	if c.sweepWorker == nil {
		return nil
	}
	return append(c.sweepWorker.Tasks(c.cfg.Outbound), sweepPlannerTask("xrpl", c.sweepPlanner, c.cfg.Sweep.PollInterval))
}

// The planner's reads, at the validated ledger: the network's id as the scanner reads it (an old rippled omits it,
// and 0 is mainnet's), and an account with the reserve's parts; an unfunded one answers xrploutbound.ErrAccountNotFound.
type xrplPlanningNode struct {
	network  *chainxrpl.Source
	accounts *xrploutbound.NodeRPC
}

func (n xrplPlanningNode) NetworkReference(ctx context.Context) (string, error) {
	id, err := n.network.NetworkID(ctx)
	if err != nil {
		return "", err
	}
	return strconv.FormatUint(uint64(id), 10), nil
}

func (n xrplPlanningNode) XRPLAccountAtValidatedLedger(ctx context.Context, address string) (sweeps.XRPLAccount, error) {
	account, err := n.accounts.AccountState(ctx, address)
	if err != nil {
		return sweeps.XRPLAccount{}, err
	}
	reserve, err := n.accounts.NetworkReserve(ctx)
	if err != nil {
		return sweeps.XRPLAccount{}, err
	}
	return sweeps.XRPLAccount{
		BalanceDrops: account.BalanceDrops, OwnerCount: account.OwnerCount, Flags: account.Flags,
		ReserveBaseDrops: reserve.BaseDrops, ReserveIncrementDrops: reserve.IncrementDrops,
	}, nil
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
	out = append(out, c.sweepTasks()...)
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
	if err := c.seed().refusal(); err != nil {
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

func (c *xrplChain) DepositAddressSources() (map[uuid.UUID]repositories.DepositAddressSource, error) {
	networkID := constants.GetXRPLBlockchainID(c.network())
	return map[uuid.UUID]repositories.DepositAddressSource{networkID: {
		AddressType: "xrpl_classic",
		Create: func(ctx context.Context, tx *gorm.DB, id uuid.UUID) (string, error) {
			wallet, err := c.manager.CreateWallet(ctx, tx, id)
			if err != nil {
				return "", err
			}
			// One derived XRPL account per deposit wallet, no destination tag.
			return wallet.GetAddress().String(), nil
		},
	}}, nil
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
	expected = append(expected, outbound.TaskNames(c.sweepTasks())...)
	return validateCanonicalTaskCoverage("XRPL", provided, expected)
}

func (c *xrplChain) network() models.XRPLNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.XRPLMainnet
	}
	return models.XRPLTestnet
}

func (c *xrplChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil {
		return nil
	}
	networkID := constants.GetXRPLBlockchainID(c.network())
	return []repositories.RuntimeAssetCapability{
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardNative,
			DepositEnabled:    c.halt == nil,
			WithdrawalEnabled: c.withdrawalWorker != nil,
			SweepEnabled:      c.sweepWorker != nil,
			SweepAssetKeys:    c.sweepAssetKeys,
		},
		{
			NetworkID: networkID,
			Standard:  models.AssetStandardXRPLIssued,
			// Nothing creates a trust line for a deposit wallet, so it cannot receive an IOU.
			DepositEnabled:    false,
			WithdrawalEnabled: c.withdrawalWorker != nil,
		},
	}
}

func (c *xrplChain) SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener {
	if c.bundle == nil {
		return nil
	}
	return plannerOpeners(c.sweepPlanner, c.sweepSkipped, c.bundle.NetworkID())
}

func (c *xrplChain) SkippedSweeps() []string {
	if c.sweepSkipped == "" {
		return nil
	}
	return []string{"network xrpl:" + c.canonicalReference() + ": " + c.sweepSkipped}
}

func (c *xrplChain) TreasuryHalts() []provisioning.TreasuryHalt { return haltList(c.halt) }

// No TokenDescriberProvider: an issued currency is an issuer plus a code, admitted at the CLI.
var (
	_ PublicAssetCapabilityProvider = (*xrplChain)(nil)
	_ SweepSessionOpenerProvider    = (*xrplChain)(nil)
	_ SweepSkipReporter             = (*xrplChain)(nil)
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
