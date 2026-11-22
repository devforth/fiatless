package chains

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"

	solana_rpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"

	"fiatless/internal/chainsync/provisioning"
	chainsolana "fiatless/internal/chainsync/solana"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/depositrecon"
	depositreaders "fiatless/internal/depositrecon/readers"
	"fiatless/internal/evmsweep"
	historysolana "fiatless/internal/historybackfill/solana"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/tasks"
	"fiatless/internal/tokenmeta"
	solanatokenmeta "fiatless/internal/tokenmeta/solana"
	"fiatless/internal/treasuryreaders"
	"fiatless/internal/walletallocation"
	"fiatless/internal/wallets/solana"
	solana_client "fiatless/pkg/blockchains/solana/client"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type solanaConfig struct {
	// No env tag: the root config owns MODE.
	Mode       config.Mode
	Mnemonic   string `env:"SOLANA_WALLET_MNEMONIC"`
	Passphrase string `env:"SOLANA_WALLET_PASSPHRASE"`
	// No static default: the endpoint depends on MODE (nodeURL).
	NodeUrl string `env:"SOLANA_NODE_URL"`
	// getBlock calls a second, and as many other calls: just under the common cap of 6 getBlock, since at a cap a
	// call lands on a whole-second window's edge and its 429 pauses getBlock for the second.
	RPS float64 `env:"SOLANA_RPS, default=5.8"`

	Canonical solanaruntime.Config

	Outbound solanaoutbound.TaskConfig

	Sweep evmsweep.SolanaSweepTaskConfig
}

type solanaChain struct {
	cfg     solanaConfig
	manager *solana.WalletManager
	deps    Deps

	bundle           *solanaruntime.Bundle
	withdrawalWorker *solanaoutbound.Worker
	sweepWorker      *evmsweep.SolanaSweepWorker
	custody          *tasks.Task
	// The custody reader's own client; the deposit reconciliation reads through it too.
	reads *solana_rpc.Client

	sweepAssetKeys []string

	assetRevision int64
}

func (c *solanaChain) Provision(ctx context.Context) error {
	if !c.cfg.Canonical.Enabled {
		return requireCanonical(
			"Solana", c.cfg.Canonical.Enabled, "SOLANA_CANONICAL_ENABLED")
	}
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
	// Before the first loader composes; compared with the read after the last one (pinAssetRevision).
	revisionBefore, err := newestActivatedAllowlistRevision(
		ctx, c.deps.DB, constants.GetSolanaBlockchainID(c.network()))
	if err != nil {
		return err
	}
	// No "off" path: without history every deposit wallet stays 'pending' and consolidation claims nothing.
	discovery, blocks, err := c.historySources()
	if err != nil {
		return err
	}
	bundle, err := solanaruntime.New(
		c.deps.DB, solana_client.NewRPC(c.nodeURL(), c.cfg.RPS), solanaruntime.Network{
			BlockchainID:     constants.GetSolanaBlockchainID(c.network()),
			Reference:        c.canonicalReference(),
			Signer:           signer,
			HistoryDiscovery: discovery, HistoryBlocks: blocks,
		}, config)
	if err != nil {
		return fmt.Errorf("compose canonical Solana runtime: %w", err)
	}
	if bundle == nil {
		return nil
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
	sweeper, err := c.buildSweepWorker(bundle.NetworkID(), bundle.ActivationHook())
	if err != nil {
		return fmt.Errorf("compose Solana consolidation worker: %w", err)
	}
	c.withdrawalWorker = worker
	c.sweepWorker = sweeper

	revisionAfter, err := newestActivatedAllowlistRevision(ctx, c.deps.DB, bundle.NetworkID())
	if err != nil {
		return err
	}
	pinned, err := pinAssetRevision("Solana", revisionBefore, revisionAfter)
	if err != nil {
		return err
	}
	c.assetRevision = pinned
	return nil
}

func (c *solanaChain) buildSweepWorker(
	networkID uuid.UUID, history walletallocation.ActivationHook,
) (*evmsweep.SolanaSweepWorker, error) {
	reference := c.canonicalReference()
	// Decide without the database first: a chain whose Init never ran has none.
	if !c.cfg.Sweep.Enabled {
		return nil, nil
	}
	if c.cfg.Mode == config.ModeMainnet {
		return nil, refuseUnacceptedMainnetLane("SOLANA_SWEEP_ENABLED", "Solana", "devnet")
	}
	if c.manager == nil {
		return nil, errors.New("Solana consolidation requires an initialized wallet manager")
	}
	entered, err := solanaSweepPolicyChain.loadBoundSweepPolicies(
		c.deps.DB, networkID, sweepNetworkBinding{Reference: reference})
	if err != nil {
		return nil, err
	}
	policies, _, err := resolveSolanaSweepPolicies(c.cfg.Sweep, entered)
	if err != nil {
		return nil, fmt.Errorf("resolve Solana consolidation configuration: %w", err)
	}
	if err := refuseUnpolicedSweepAssets(c.deps.DB, networkID, "Solana"); err != nil {
		return nil, err
	}
	c.sweepAssetKeys = policies.AssetKeys(evmsweep.SolanaProfile.Namespace, reference)
	if history == nil {
		return nil, errors.New(
			"Solana consolidation requires the wallet-history lane: every deposit " +
				"wallet stays at history_sync_status = 'pending' without it, and the " +
				"sweep claim query requires 'completed', so the lane would claim " +
				"nothing and report success")
	}

	sweepConfig := c.cfg.Sweep
	// Own client: a balance read queued behind slot reads quotes a plan on a stale observation.
	rpcClient := solana_client.NewRPC(c.nodeURL(), c.cfg.RPS)
	outbound, err := solanaoutbound.NewNodeRPC(rpcClient, "")
	if err != nil {
		return nil, err
	}
	node, err := evmsweep.NewSolanaSweepNode(rpcClient, outbound, "")
	if err != nil {
		return nil, err
	}
	observation, err := evmsweep.NewSolanaObservationNetwork(
		networkID, reference, solanaSweepProviderID, node,
	)
	if err != nil {
		return nil, err
	}
	planning, err := evmsweep.NewSolanaPlanningNetwork(
		networkID, reference, solanaSweepProviderID, node,
		sweepConfig.LamportsPerSignature,
	)
	if err != nil {
		return nil, err
	}
	store, err := evmsweep.NewStore(c.deps.DB, policies)
	if err != nil {
		return nil, err
	}
	resolver, err := newSolanaSweepSourceSignerResolver(
		networkID, wallet.NewSLIP10Ed25519KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase),
	)
	if err != nil {
		return nil, err
	}
	executions, err := evmsweep.NewSolanaExecutionStore(c.deps.DB, policies, resolver)
	if err != nil {
		return nil, err
	}
	// Separate broadcaster: SolanaSweepNode cannot broadcast, so no observation or fee path can move money.
	return evmsweep.NewSolanaSweepWorker(
		store, executions, observation, planning, outbound,
		sweepConfig.WorkerConfig(),
	)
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

func (c *solanaChain) ActivationHook() walletallocation.ActivationHook {
	if c.bundle == nil {
		return nil
	}
	return c.bundle.ActivationHook()
}

func (c *solanaChain) buildWithdrawalWorker(networkID uuid.UUID) (*solanaoutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled {
		return nil, nil
	}
	if c.cfg.Mode == config.ModeMainnet {
		return nil, refuseUnacceptedMainnetLane("SOLANA_OUTBOUND_ENABLED", "Solana", "devnet")
	}
	if c.manager == nil {
		return nil, errors.New("Solana withdrawals require an initialized wallet manager")
	}
	if err := tasks.ValidatePollInterval(
		"SOLANA_OUTBOUND_POLL_INTERVAL", c.cfg.Outbound.PollInterval); err != nil {
		return nil, err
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
	if err := c.seed().refusal(c.cfg.Mode); err != nil {
		return false, err
	}
	c.deps = d

	nodeURL := c.nodeURL()
	keyGen := wallet.NewSLIP10Ed25519KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase)
	rpcClient := solana_client.NewRPC(nodeURL, c.cfg.RPS)
	client := solana_client.NewSolana(rpcClient)

	c.manager = solana.NewWalletManager(keyGen, client, d.Repos, c.network())
	if err := c.manager.Init(); err != nil {
		return false, fmt.Errorf("initialize solana wallet manager: %w", c.seed().custodyRoot(err))
	}
	return true, nil
}

func (c *solanaChain) DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error) {
	networkID := constants.GetSolanaBlockchainID(c.network())
	allocator, err := walletallocation.NewManagerAllocator(
		networkID,
		"solana_base58",
		func(ctx context.Context, id uuid.UUID) (string, error) {
			wallet, err := c.manager.CreateWalletWithID(ctx, id)
			if err != nil {
				return "", err
			}
			return wallet.GetAddress().String(), nil
		},
	)
	if err != nil {
		return nil, err
	}
	return []*walletallocation.ManagerAllocator{allocator}, nil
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
	if c.sweepWorker != nil {
		out = append(out, c.sweepWorker.Tasks(c.cfg.Sweep)...)
	}
	if history := c.bundle.HistoryTask(); history != nil {
		out = append(out, *history)
	}
	return out
}

func (c *solanaChain) ValidateTasks(provided []tasks.Task) error {
	if !c.cfg.Canonical.Enabled {
		return nil
	}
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
	if c.sweepWorker != nil {
		expected = append(expected, c.sweepWorker.TaskNames(c.cfg.Sweep)...)
	}
	return validateCanonicalTaskCoverage("Solana", provided, expected)
}

func (c *solanaChain) network() models.SolanaNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.SolanaMainnet
	}
	return models.SolanaDevnet
}

// Mainnet never falls back: its public endpoint is rate-limited and not for production, so unset leaves Solana out.
func (c *solanaChain) nodeURL() string {
	if c.cfg.NodeUrl != "" || c.network() == models.SolanaMainnet {
		return c.cfg.NodeUrl
	}
	return "https://api.devnet.solana.com"
}

// No Token-2022: transfer hooks and fees make the amount that arrives differ from the amount sent.
func (c *solanaChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	// Zero means the pin was refused (a split process): advertise nothing.
	if c.bundle == nil || c.assetRevision == 0 {
		return nil
	}
	networkID := constants.GetSolanaBlockchainID(c.network())
	return []repositories.RuntimeAssetCapability{
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardNative,
			AllowlistRevision: c.assetRevision,
			// The scanner adopts admissions in-process; without this every asset goes dark until a restart.
			LiveRevision:      c.bundle.Revision,
			DepositEnabled:    true,
			WithdrawalEnabled: c.withdrawalWorker != nil,
			SweepEnabled:      c.sweepWorker != nil,
			SweepAssetKeys:    c.sweepAssetKeys,
		},
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardSolanaSPL,
			AllowlistRevision: c.assetRevision,
			LiveRevision:      c.bundle.Revision,
			SweepEnabled:      c.sweepWorker != nil,
			SweepAssetKeys:    c.sweepAssetKeys,
			// No SPL deposit: nothing creates the rent-funded token account a deposit wallet needs to receive a mint.
			DepositEnabled:    false,
			WithdrawalEnabled: c.withdrawalWorker != nil,
		},
	}
}

func (c *solanaChain) SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener {
	if c.sweepWorker == nil || c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]SweepSessionOpener{c.bundle.NetworkID(): c.sweepWorker}
}

func (c *solanaChain) LiveRevisions() map[uuid.UUID]func() int64 {
	if c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]func() int64{c.bundle.NetworkID(): c.bundle.Revision}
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

var (
	_ PublicAssetCapabilityProvider = (*solanaChain)(nil)
	_ ActivationHookProvider        = (*solanaChain)(nil)
	_ SweepSessionOpenerProvider    = (*solanaChain)(nil)
	_ LiveRevisionProvider          = (*solanaChain)(nil)
	_ TokenDescriberProvider        = (*solanaChain)(nil)
	_ tokenReaderOpener             = (*solanaChain)(nil)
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
		Mainnet:            c.cfg.Mode == config.ModeMainnet,
		ChangeReason:       "initial Solana custody binding",
	}, nil
}

const (
	// Distinct from the withdrawal lane's "solana-jsonrpc" so an audit can tell which lane wrote a row.
	solanaSweepProviderID = "solana-sweep-jsonrpc"

	// Both keys sign every consolidation (treasury pays the fee, deposit wallet is the authority), so the labels differ.
	solanaSweepSignerKeyReferenceLabel   = "solana-sweep-source"
	solanaSweepTreasuryKeyReferenceLabel = "solana-sweep-treasury"
	solanaSweepSignerKeyVersion          = "solana-address-v1"
)

func resolveSolanaSweepPolicies(
	config evmsweep.SolanaSweepTaskConfig,
	policies []evmsweep.AssetPolicy,
) (evmsweep.PolicySet, bool, error) {
	return resolveSweepPolicies(
		solanaSweepPolicyChain, config.Enabled, config.PollInterval, policies,
		func() error {
			// Validated here as well as in NewSolanaPlanningNetwork so the failure names the setting.
			if config.LamportsPerSignature <= 0 {
				return errors.New(
					"SOLANA_SWEEP_LAMPORTS_PER_SIGNATURE must be positive: a zero base fee " +
						"would quote a consolidation as costing nothing",
				)
			}
			return nil
		},
	)
}

type registrySolanaSweepSourceSignerResolver struct {
	blockchainID uuid.UUID
	keyGenerator *wallet.SLIP10Ed25519KeyGenerator
}

func newSolanaSweepSourceSignerResolver(
	blockchainID uuid.UUID,
	keyGenerator *wallet.SLIP10Ed25519KeyGenerator,
) (evmsweep.SolanaSourceSignerResolver, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("Solana sweep source signer requires a blockchain ID")
	}
	if nilEVMSweepResolverDependency(keyGenerator) {
		return nil, errors.New("Solana sweep source signer requires a key generator")
	}
	return &registrySolanaSweepSourceSignerResolver{
		blockchainID: blockchainID, keyGenerator: keyGenerator,
	}, nil
}

// The derived address must equal the recorded one: the builder takes both accounts from the signers.
func (resolver *registrySolanaSweepSourceSignerResolver) ResolveSolanaSourceSigner(
	ctx context.Context,
	identity evmsweep.SourceSignerIdentity,
) (evmsweep.ResolvedSolanaSourceSigner, error) {
	if ctx == nil {
		return evmsweep.ResolvedSolanaSourceSigner{}, errors.New("context is required")
	}
	if err := ctx.Err(); err != nil {
		return evmsweep.ResolvedSolanaSourceSigner{}, err
	}
	if !resolver.validIdentity(identity) {
		return evmsweep.ResolvedSolanaSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	privateKey, derivationErr := resolver.keyGenerator.CreateEd25519PrivateKey(
		utils.SolanaCoinType, 0, 0, identity.WalletIndex,
	)
	if err := ctx.Err(); err != nil {
		return evmsweep.ResolvedSolanaSourceSigner{}, err
	}
	if derivationErr != nil || len(privateKey) != ed25519.PrivateKeySize {
		return evmsweep.ResolvedSolanaSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	signer, err := solanaoutbound.NewKeySigner(&privateKey)
	if err != nil {
		return evmsweep.ResolvedSolanaSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	// Compared exactly: base58 is case-significant.
	if signer.Address() != identity.SourceAddress {
		return evmsweep.ResolvedSolanaSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	label := solanaSweepSignerKeyReferenceLabel
	if identity.Role == evmsweep.SignerRoleTreasury {
		label = solanaSweepTreasuryKeyReferenceLabel
	}
	// Lowercase throughout, so every component is a UUID or a number; no chain id, Solana has none.
	reference := fmt.Sprintf(
		"local://%s/%s/%s/%s/%s/%d/%d",
		label,
		identity.BlockchainID,
		identity.DepositWalletID,
		identity.WalletMetaID,
		identity.WalletID,
		utils.SolanaCoinType,
		identity.WalletIndex,
	)
	resolved, err := evmsweep.NewResolvedSolanaSourceSigner(
		signer, reference, solanaSweepSignerKeyVersion,
	)
	if err != nil {
		return evmsweep.ResolvedSolanaSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	return resolved, nil
}

// A non-zero EIP-155 chain id means an identity built for an EVM chain.
func (resolver *registrySolanaSweepSourceSignerResolver) validIdentity(
	identity evmsweep.SourceSignerIdentity,
) bool {
	return resolver != nil &&
		!nilEVMSweepResolverDependency(resolver.keyGenerator) &&
		validEVMSweepSignerRole(identity.Role) &&
		// The treasury is the main wallet, which is index 0 by construction.
		(identity.Role != evmsweep.SignerRoleTreasury || identity.WalletIndex == 0) &&
		identity.BlockchainID != uuid.Nil &&
		identity.BlockchainID == resolver.blockchainID &&
		identity.EVMSweepItemID != uuid.Nil &&
		identity.DepositWalletID != uuid.Nil &&
		identity.WalletID != uuid.Nil &&
		identity.WalletMetaID != uuid.Nil &&
		identity.EIP155ChainID == 0 &&
		identity.CoinType == utils.SolanaCoinType &&
		identity.WalletIndex < firstHardenedBIP32Index &&
		identity.SourceAddress != "" &&
		identity.DerivationPath != ""
}
