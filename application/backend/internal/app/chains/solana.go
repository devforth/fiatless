package chains

import (
	"context"
	"errors"
	"fmt"

	solana_rpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	depositreaders "github.com/devforth/fiatless/application/backend/internal/depositrecon/readers"
	historysolana "github.com/devforth/fiatless/application/backend/internal/historybackfill/solana"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
	solanatokenmeta "github.com/devforth/fiatless/application/backend/internal/tokenmeta/solana"
	"github.com/devforth/fiatless/application/backend/internal/treasuryreaders"
	"github.com/devforth/fiatless/application/backend/internal/wallets/solana"
	solana_client "github.com/devforth/fiatless/application/backend/pkg/blockchains/solana/client"
	"github.com/devforth/fiatless/application/backend/pkg/utils"
	"github.com/devforth/fiatless/application/backend/pkg/wallet"
	"gorm.io/gorm"
)

type solanaConfig struct {
	// No env tag: the root config owns MODE.
	Mode       config.Mode
	Mnemonic   string `env:"SOLANA_WALLET_MNEMONIC"`
	Passphrase string `env:"SOLANA_WALLET_PASSPHRASE"`
	// No default: unset leaves Solana out, named.
	NodeUrl string `env:"SOLANA_NODE_URL"`
	// getBlock calls a second, and as many other calls: just under the common cap of 6 getBlock, since at a cap a
	// call lands on a whole-second window's edge and its 429 pauses getBlock for the second.
	RPS float64 `env:"SOLANA_RPS, default=5.8"`

	Canonical solanaruntime.Config

	Outbound solanaoutbound.TaskConfig

	Sweep solanaSweepConfig
}

type solanaChain struct {
	cfg     solanaConfig
	manager *solana.WalletManager
	deps    Deps

	bundle           *solanaruntime.Bundle
	withdrawalWorker *solanaoutbound.Worker
	sweepWorker      *solanaoutbound.SweepWorker
	sweepPlanner     *sweeps.Planner
	custody          *tasks.Task
	// The custody reader's own client; the deposit reconciliation reads through it too.
	reads *solana_rpc.Client

	sweepAssetKeys func() []string
	// Why the sweep lane was left out, named on /readyz and the network page; empty when it composed.
	sweepSkipped string

	// Set when the bound treasury is not this seed's: no address, payout or sweep, named on /readyz.
	halt *provisioning.TreasuryHalt
}

func (c *solanaChain) Provision(ctx context.Context) error {
	if err := nodeURLGate(c.cfg.Mode, "SOLANA_NODE_URL", c.nodeURL()); err != nil {
		return err
	}
	config := c.cfg.Canonical
	if config.Owner == "" {
		config.Owner = "fiatless-solana"
	}
	signer, err := c.signerBinding()
	if err != nil {
		return err
	}
	if c.halt != nil {
		signer = nil
	}
	// No "off" path: without history every deposit wallet stays 'pending' and consolidation claims nothing.
	discovery, blocks, err := c.historySources()
	if err != nil {
		return err
	}
	freshness, err := c.freshness()
	if err != nil {
		return err
	}
	bundle, err := solanaruntime.New(
		c.deps.DB, solana_client.NewRPC(c.nodeURL(), c.cfg.RPS), solanaruntime.Network{
			BlockchainID:     constants.GetSolanaBlockchainID(c.network()),
			Reference:        c.canonicalReference(),
			Signer:           signer,
			HistoryDiscovery: discovery, HistoryBlocks: blocks, Freshness: freshness,
		}, config)
	if err != nil {
		return fmt.Errorf("compose canonical Solana runtime: %w", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		return fmt.Errorf("provision canonical Solana runtime: %w", err)
	}
	c.bundle = bundle
	// Own client, so the readers and the scanner never starve each other.
	c.reads = solana_client.NewRPC(c.nodeURL(), c.cfg.RPS)
	custody := treasuryreaders.Solana(c.deps.DB, bundle.NetworkID(), c.reads)
	c.custody = &custody

	worker, err := c.buildWithdrawalWorker(bundle.NetworkID())
	if err != nil {
		return fmt.Errorf("compose Solana withdrawal worker: %w", err)
	}
	sweeper, planner, err := c.buildSweepLane(bundle.NetworkID(), bundle.HasHistory())
	if err != nil {
		return fmt.Errorf("compose Solana consolidation worker: %w", err)
	}
	c.withdrawalWorker = worker
	c.sweepWorker, c.sweepPlanner = sweeper, planner
	return nil
}

func (c *solanaChain) buildSweepLane(
	networkID uuid.UUID, hasHistory bool,
) (*solanaoutbound.SweepWorker, *sweeps.Planner, error) {
	reference := c.canonicalReference()
	// Decide without the database first: a chain whose Init never ran has none.
	if c.halt != nil {
		return nil, nil, nil
	}
	// Left out and named, not refused: the chain's deposits and payouts run on.
	if !hasHistory {
		c.sweepSkipped = "no wallet-history lane is composed: every deposit wallet stays at history_sync_status " +
			"'pending' without it and the planner plans only 'completed' ones, so the lane would sweep nothing"
		applog.L().Error("Solana sweep lane skipped", "reason", c.sweepSkipped)
		return nil, nil, nil
	}
	if c.manager == nil {
		return nil, nil, errors.New("Solana consolidation requires an initialized wallet manager")
	}
	policies, err := solanaSweepPolicyChain.livePolicies(context.Background(), c.deps.DB,
		[]sweeps.PolicyNetwork{solanaSweepPolicyChain.network(networkID, 0, reference)})
	if err != nil {
		return nil, nil, err
	}
	c.sweepAssetKeys = func() []string { return policies.AssetKeys(networkID) }
	store, err := solanaoutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, nil, err
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, nil, fmt.Errorf("load Solana treasury wallet: %w", err)
	}
	// The treasury pays every sweep's fee, so it co-signs each one.
	treasury, err := solanaoutbound.NewKeySigner(mainWallet.GetPrivateKey())
	if err != nil {
		return nil, nil, err
	}
	keys, err := solanaoutbound.NewDepositKeys(wallet.NewSLIP10Ed25519KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase))
	if err != nil {
		return nil, nil, err
	}
	// Own client: a balance read queued behind slot reads prices a plan on a stale observation.
	rpcClient := solana_client.NewRPC(c.nodeURL(), c.cfg.RPS)
	node, err := solanaoutbound.NewNodeRPC(rpcClient, "")
	if err != nil {
		return nil, nil, err
	}
	worker, err := solanaoutbound.NewSweepWorker(store, node, treasury, keys, c.cfg.Outbound.SweepWorkerConfig(networkID))
	if err != nil {
		return nil, nil, err
	}
	reads, err := solanaoutbound.NewReadNode(rpcClient, node)
	if err != nil {
		return nil, nil, err
	}
	planner, err := sweeps.NewPlanner(c.deps.DB, policies, solanaoutbound.SweepOwner+"-planner",
		map[uuid.UUID]sweeps.Family{networkID: sweeps.SolanaFamily{
			Node: reads, Network: sweeps.ReferenceNetwork{BlockchainID: networkID, Reference: reference},
			LamportsPerSignature: solanaoutbound.LamportsPerSignature,
		}})
	if err != nil {
		return nil, nil, err
	}
	return worker, planner, nil
}

func (c *solanaChain) sweepTasks() []tasks.Task {
	if c.sweepWorker == nil {
		return nil
	}
	return append(c.sweepWorker.Tasks(c.cfg.Outbound), sweepPlannerTask("solana", c.sweepPlanner, c.cfg.Sweep.PollInterval))
}

// Its own client, as each history reader has: none starves another's rate limit.
func (c *solanaChain) freshness() (*historysolana.Freshness, error) {
	client := solana_client.NewRPC(c.nodeURL(), c.cfg.RPS)
	index, err := historysolana.NewNodeDiscovery(client)
	if err != nil {
		return nil, err
	}
	return historysolana.NewFreshness(index, client)
}

// Own client, not the scanner's: a backfill sharing its rate limiter lets either starve the other.
func (c *solanaChain) historySources() (historysolana.Discovery, historysolana.BlockSource, error) {
	rpcClient := solana_client.NewRPC(c.nodeURL(), c.cfg.RPS)
	discovery, err := historysolana.NewNodeDiscovery(rpcClient)
	if err != nil {
		return nil, nil, fmt.Errorf("compose Solana history discovery: %w", err)
	}
	// The live scanner's pass too, or a history walk would wait forever on the transaction it skips.
	passUnreadable, err := chainsolana.ParsePassUnreadable(c.cfg.Canonical.PassUnreadable)
	if err != nil {
		return nil, nil, fmt.Errorf("SOLANA_CANONICAL_PASS_UNREADABLE: %w", err)
	}
	// Reads at `finalized`; a `confirmed` read could import a transaction the cluster later drops.
	blocks, err := chainsolana.NewRPCSource(rpcClient, chainsolana.RPCSourceConfig{PassUnreadable: passUnreadable})
	if err != nil {
		return nil, nil, fmt.Errorf("compose Solana history block source: %w", err)
	}
	return discovery, blocks, nil
}

func (c *solanaChain) buildWithdrawalWorker(networkID uuid.UUID) (*solanaoutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled || c.halt != nil {
		return nil, nil
	}
	if c.manager == nil {
		return nil, errors.New("Solana withdrawals require an initialized wallet manager")
	}
	store, err := solanaoutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, err
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("load Solana treasury wallet: %w", err)
	}
	signer, err := solanaoutbound.NewKeySigner(mainWallet.GetPrivateKey())
	if err != nil {
		return nil, err
	}
	if address := mainWallet.GetAddress().String(); signer.Address() != address {
		return nil, fmt.Errorf(
			"Solana treasury signer holds %s but the wallet manager derived %s",
			signer.Address(), address)
	}
	// Own client: a send queued behind slot reads can outlive its blockhash.
	node, err := solanaoutbound.NewNodeRPC(solana_client.NewRPC(c.nodeURL(), c.cfg.RPS), "")
	if err != nil {
		return nil, err
	}
	return solanaoutbound.NewWorker(store, node, signer, c.cfg.Outbound.WorkerConfig(networkID))
}

func (c *solanaChain) canonicalReference() string {
	if c.network() == models.SolanaMainnet {
		return solanaruntime.MainnetReference
	}
	return solanaruntime.DevnetReference
}

func (c *solanaChain) Name() string { return "Solana" }

func (c *solanaChain) Config() any { return &c.cfg }

func (c *solanaChain) ApplyProcessMode(mode config.Mode) error {
	return applyProcessMode(&c.cfg.Mode, mode, c.Name())
}

func (c *solanaChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{constants.GetSolanaBlockchainID(c.network())}
}

func (c *solanaChain) Init(d Deps) (bool, error) {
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

	keyGen := wallet.NewSLIP10Ed25519KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase)
	c.manager = solana.NewWalletManager(keyGen, d.Repos, c.network())
	signer, err := c.signerBinding()
	if err != nil {
		return false, err
	}
	// Before the custody root: a seed that derives another treasury must not write a second one.
	c.halt, err = treasuryHalt(d.Context, d.DB, solanaruntime.Namespace+":"+c.canonicalReference(),
		constants.GetSolanaBlockchainID(c.network()), signer, c.seed())
	if err != nil {
		return false, err
	}
	if c.halt == nil {
		if err := c.manager.Init(); err != nil {
			return false, fmt.Errorf("initialize solana wallet manager: %w", c.seed().custodyRoot(err))
		}
	}
	return true, nil
}

func (c *solanaChain) DepositAddressSources() (map[uuid.UUID]repositories.DepositAddressSource, error) {
	networkID := constants.GetSolanaBlockchainID(c.network())
	return map[uuid.UUID]repositories.DepositAddressSource{networkID: {
		AddressType: "solana_base58",
		Create: func(ctx context.Context, tx *gorm.DB, id uuid.UUID) (string, error) {
			wallet, err := c.manager.CreateWallet(ctx, tx, id)
			if err != nil {
				return "", err
			}
			return wallet.GetAddress().String(), nil
		},
	}}, nil
}

func (c *solanaChain) Tasks() []tasks.Task {
	// Nil until Provision succeeds, so a mis-sequenced startup schedules nothing rather than half its ingestion.
	if c.bundle == nil {
		return nil
	}
	out := c.bundle.Tasks()
	if c.custody != nil {
		out = append(out, *c.custody,
			depositrecon.Task(c.deps.DB, c.bundle.NetworkID(), depositreaders.Solana(c.reads)))
	}
	if c.withdrawalWorker != nil {
		out = append(out, c.withdrawalWorker.Tasks(c.cfg.Outbound)...)
	}
	out = append(out, c.sweepTasks()...)
	if history := c.bundle.HistoryTask(); history != nil {
		out = append(out, *history)
	}
	return out
}

func (c *solanaChain) ValidateTasks(provided []tasks.Task) error {
	if c.bundle == nil {
		return errors.New("canonical Solana runtime is not provisioned")
	}
	expected := append(canonicalScannerTasks("solana", c.bundle.NetworkID().String()),
		treasuryreaders.SolanaTaskName(c.bundle.NetworkID()), depositrecon.TaskName(c.bundle.NetworkID()))
	if history := c.bundle.HistoryTask(); history != nil {
		expected = append(expected, history.Name)
	}
	if c.withdrawalWorker != nil {
		expected = append(expected, c.withdrawalWorker.TaskNames(c.cfg.Outbound)...)
	}
	expected = append(expected, outbound.TaskNames(c.sweepTasks())...)
	return validateCanonicalTaskCoverage("Solana", provided, expected)
}

func (c *solanaChain) network() models.SolanaNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.SolanaMainnet
	}
	return models.SolanaDevnet
}

// Never a public endpoint: they are rate-limited and not for production, so unset leaves Solana out.
func (c *solanaChain) nodeURL() string {
	return c.cfg.NodeUrl
}

// No Token-2022: transfer hooks and fees make the amount that arrives differ from the amount sent.
func (c *solanaChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil {
		return nil
	}
	networkID := constants.GetSolanaBlockchainID(c.network())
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
			NetworkID:      networkID,
			Standard:       models.AssetStandardSolanaSPL,
			SweepEnabled:   c.sweepWorker != nil,
			SweepAssetKeys: c.sweepAssetKeys,
			// No SPL deposit: nothing creates the rent-funded token account a deposit wallet needs to receive a mint.
			DepositEnabled:    false,
			WithdrawalEnabled: c.withdrawalWorker != nil,
		},
	}
}

func (c *solanaChain) SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener {
	if c.bundle == nil {
		return nil
	}
	return plannerOpeners(c.sweepPlanner, c.sweepSkipped, c.bundle.NetworkID())
}

func (c *solanaChain) SkippedSweeps() []string {
	if c.sweepSkipped == "" {
		return nil
	}
	return []string{"network solana:" + c.canonicalReference() + ": " + c.sweepSkipped}
}

func (c *solanaChain) TokenDescribers() map[uuid.UUID]tokenmeta.Describer {
	if c.manager == nil {
		return nil
	}
	return map[uuid.UUID]tokenmeta.Describer{
		constants.GetSolanaBlockchainID(c.network()): solanatokenmeta.NewSPLDescriber(
			solana_client.NewRPC(c.nodeURL(), c.cfg.RPS)),
	}
}

func (c *solanaChain) openTokenReader(ctx context.Context, _ uuid.UUID) (tokenmeta.Describer, func(), error) {
	if err := nodeURLGate(c.cfg.Mode, "SOLANA_NODE_URL", c.nodeURL()); err != nil {
		return nil, nil, err
	}
	node := solana_client.NewRPC(c.nodeURL(), c.cfg.RPS)
	if err := solanaruntime.VerifyGenesis(ctx, node, c.canonicalReference()); err != nil {
		return nil, nil, fmt.Errorf("verify the Solana node at SOLANA_NODE_URL: %w", err)
	}
	return solanatokenmeta.NewSPLDescriber(node), func() {}, nil
}

func (c *solanaChain) TreasuryHalts() []provisioning.TreasuryHalt { return haltList(c.halt) }

var (
	_ PublicAssetCapabilityProvider = (*solanaChain)(nil)
	_ SweepSessionOpenerProvider    = (*solanaChain)(nil)
	_ SweepSkipReporter             = (*solanaChain)(nil)
	_ TokenDescriberProvider        = (*solanaChain)(nil)
	_ tokenReaderOpener             = (*solanaChain)(nil)
	_ TreasuryHaltReporter          = (*solanaChain)(nil)
)

// Keys are ed25519 but the path is BIP-44 shaped, and "bip44" is what the binding records.
func (c *solanaChain) signerBinding() (*provisioning.SignerBinding, error) {
	if c.manager == nil {
		return nil, errors.New("Solana custody binding requires an initialized wallet manager")
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("derive the Solana treasury address: %w", err)
	}
	return &provisioning.SignerBinding{
		Profile:            localSignerProfile,
		DerivationScheme:   "bip44",
		CoinType:           utils.SolanaCoinType,
		MainAddress:        mainWallet.GetAddress().String(),
		MainDerivationPath: c.manager.MainDerivationPath(),
		ChangeReason:       "initial Solana custody binding",
	}, nil
}
