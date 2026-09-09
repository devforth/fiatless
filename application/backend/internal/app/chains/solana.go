package chains

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"fiatless/internal/chainsync/provisioning"
	chainsolana "fiatless/internal/chainsync/solana"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/evmsweep"
	historysolana "fiatless/internal/historybackfill/solana"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/tasks"
	"fiatless/internal/tokenmeta"
	solanatokenmeta "fiatless/internal/tokenmeta/solana"
	"fiatless/internal/walletallocation"
	"fiatless/internal/wallets/solana"
	solana_client "fiatless/pkg/blockchains/solana/client"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type solanaConfig struct {
	// Mode is injected from config.Config; it has no env tag.
	Mode       config.Mode
	Mnemonic   string `env:"SOLANA_WALLET_MNEMONIC"`
	Passphrase string `env:"SOLANA_WALLET_PASSPHRASE"`
	// NodeUrl has no static default: the right endpoint depends on MODE; see nodeURL().
	NodeUrl string  `env:"SOLANA_NODE_URL"`
	RPS     float64 `env:"SOLANA_RPS, default=10"`

	// Canonical is the only thing that ingests Solana; switching it off is refused.
	Canonical solanaruntime.Config

	// Outbound is composed only alongside the canonical runtime: its recovery
	// step needs a fresh canonical checkpoint before it calls a transaction dead.
	Outbound solanaoutbound.TaskConfig

	// Sweep consolidates deposit wallets into the treasury, which is what
	// refills the balance the withdrawal lane spends from.
	Sweep evmsweep.SolanaSweepTaskConfig
	// SweepPoliciesJSON carries no namespace or reference: both follow from this
	// deployment's mode, and a mistyped cluster reference would produce a policy
	// that matches nothing, and a lane matching no policy never claims a session.
	SweepPoliciesJSON string `env:"SOLANA_SWEEP_POLICIES_JSON"`
}

type solanaChain struct {
	cfg     solanaConfig
	manager *solana.WalletManager
	deps    Deps

	// bundle is the composed canonical runtime, non-nil only after a successful
	// Provision.
	bundle *solanaruntime.Bundle
	// withdrawalWorker is the outbound lane, non-nil only when it is switched on.
	withdrawalWorker *solanaoutbound.Worker
	// sweepWorker is the consolidation lane, non-nil only when it is switched on.
	sweepWorker *evmsweep.SolanaSweepWorker

	// sweepAssetKeys are the asset keys the composed policy names; the published
	// sweep capability is ANDed with membership.
	sweepAssetKeys []string

	// assetRevision is the allowlist revision every decoder this process
	// composed is pinned to; see pinAssetRevision.
	assetRevision int64
}

// Provision composes and provisions the canonical Solana runtime. It runs after
// Init and before any worker starts, and is idempotent. Fail-closed: an
// unprovisionable runtime aborts startup rather than running with no ingestion.
func (c *solanaChain) Provision(ctx context.Context) error {
	if !c.cfg.Canonical.Enabled {
		return requireCanonical(
			"Solana", c.cfg.Canonical.Enabled, "SOLANA_CANONICAL_ENABLED")
	}
	config := c.cfg.Canonical
	if config.Owner == "" {
		config.Owner = "fiatless-solana"
	}
	signer, err := c.signerBinding()
	if err != nil {
		return err
	}
	// Read before the first loader composes; every lane selects its assets
	// between this read and the one at the end of Provision.
	revisionBefore, err := newestActivatedAllowlistRevision(
		ctx, c.deps.DB, constants.GetSolanaBlockchainID(c.network()))
	if err != nil {
		return err
	}
	// There is no "off" path for the history lane: without it every deposit
	// wallet stays at history_sync_status = 'pending' forever and
	// consolidation claims nothing.
	discovery, blocks, err := c.historySources()
	if err != nil {
		return err
	}
	bundle, err := solanaruntime.New(
		c.deps.DB, solana_client.NewRPC(c.nodeURL(), c.cfg.RPS), solanaruntime.Network{
			BlockchainID: constants.GetSolanaBlockchainID(c.network()),
			Reference:    c.canonicalReference(),
			Signer:       signer,
			// The sweep lane's claim queries require chain_asset_states.sweep_enabled
			// and nothing else writes that column; deriving it from the operator's
			// switch keeps the flag and the lane in agreement in both directions.
			SweepEnabled:     c.cfg.Sweep.Enabled,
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

// buildSweepWorker composes the Solana consolidation lane; (nil, nil) when
// SOLANA_SWEEP_ENABLED is unset. Mainnet is refused for the lane's own reason:
// a consolidation that never lands cannot release its fee hold, because the
// no-send proof in protect_evm_sweep_leg_execution reads only the Tron sidecar,
// so the hold stays active and understates the project's balance permanently.
// history is the runtime's composed history lane: nextReservableSweepItem
// requires history_sync_status = 'completed', which only that lane writes.
func (c *solanaChain) buildSweepWorker(
	networkID uuid.UUID, history walletallocation.ActivationHook,
) (*evmsweep.SolanaSweepWorker, error) {
	reference := c.canonicalReference()
	policies, enabled, err := resolveSolanaSweepPolicies(
		c.cfg.Sweep, c.cfg.SweepPoliciesJSON, reference,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve Solana consolidation configuration: %w", err)
	}
	if !enabled {
		return nil, nil
	}
	if c.cfg.Mode == config.ModeMainnet {
		return nil, errors.New(
			"SOLANA_SWEEP_ENABLED=true is refused on mainnet: a consolidation that " +
				"never lands cannot release its fee hold, because " +
				"protect_evm_sweep_leg_execution's no-send proof still reads only the " +
				"Tron sidecar, so the hold stays active and permanently understates " +
				"the project's available balance; mainnet Solana consolidates once " +
				"the expired-unsent item in G5 of docs/V1-DEFINITION-OF-DONE.md lands")
	}
	if c.manager == nil {
		return nil, errors.New("Solana consolidation requires an initialized wallet manager")
	}
	// Provisioning sets sweep_enabled from SOLANA_SWEEP_ENABLED, so this normally
	// passes; it catches an asset quarantined afterwards, which would otherwise
	// silence the lane rather than stop it.
	if err := assertSweepableAssets(
		c.deps.DB, networkID, "Solana", "SOLANA_SWEEP_ENABLED"); err != nil {
		return nil, err
	}
	// The converse: every asset carrying the capability must be one this process
	// can plan, or an operator's `enable-asset -sweep` on a token the policy does
	// not name is a permanent, silent skip advertised as consolidation.
	if err := refuseUnpolicedSweepAssets(
		c.deps.DB, networkID, "Solana", "SOLANA_SWEEP_POLICIES_JSON",
		policies.AssetKeys(evmsweep.SolanaProfile.Namespace, reference),
	); err != nil {
		return nil, err
	}
	// The same set the guard checked is what may be advertised.
	c.sweepAssetKeys = policies.AssetKeys(evmsweep.SolanaProfile.Namespace, reference)
	// Checked on the composed lane, not a flag: a nil hook here means no
	// wallet ever leaves history_sync_status = 'pending'.
	if history == nil {
		return nil, errors.New(
			"Solana consolidation requires the wallet-history lane: every deposit " +
				"wallet stays at history_sync_status = 'pending' without it, and the " +
				"sweep claim query requires 'completed', so the lane would claim " +
				"nothing and report success")
	}

	sweepConfig := c.cfg.Sweep
	// Its own client, not the scanner's: a balance read queued behind a backlog
	// of slot reads is a plan quoted against a stale observation.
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
	// The fee policy digest is derived from the base fee inside
	// NewSolanaPlanningNetwork; a configured one would go stale against the price.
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
	// The broadcaster is a separate argument: SolanaSweepNode cannot broadcast
	// by construction, so an observation or fee-quote path cannot move money.
	return evmsweep.NewSolanaSweepWorker(
		store, executions, observation, planning, outbound,
		sweepConfig.WorkerConfig(),
	)
}

// historySources builds what the bounded history lane reads: which slots an
// address appears in, and those slots' contents. Both on their own client,
// not the scanner's: a backfill sharing a rate limiter with the live scanner
// lets either starve the other. The runtime composes the lane itself, against
// the live decoder, at Provision and again at every allowlist adoption.
func (c *solanaChain) historySources() (historysolana.Discovery, historysolana.BlockSource, error) {
	rpcClient := solana_client.NewRPC(c.nodeURL(), c.cfg.RPS)
	discovery, err := historysolana.NewNodeDiscovery(rpcClient)
	if err != nil {
		return nil, nil, fmt.Errorf("compose Solana history discovery: %w", err)
	}
	// The zero config reads at `finalized`, matching the runtime's source; a
	// `confirmed` read could import a transaction the cluster later drops.
	blocks, err := chainsolana.NewRPCSource(rpcClient, chainsolana.RPCSourceConfig{})
	if err != nil {
		return nil, nil, fmt.Errorf("compose Solana history block source: %w", err)
	}
	return discovery, blocks, nil
}

// ActivationHook freezes H and enqueues an H-bounded history job inside the
// wallet-allocation transaction, satisfying chains.ActivationHookProvider.
func (c *solanaChain) ActivationHook() walletallocation.ActivationHook {
	if c.bundle == nil {
		return nil
	}
	return c.bundle.ActivationHook()
}

// buildWithdrawalWorker binds the treasury key and the cluster's send call to
// the durable outbound state machine; (nil, nil) when switched off. Mainnet is
// refused while the A0 defects in docs/V1-DEFINITION-OF-DONE.md stand:
// ambiguous-send recovery gates on wall-clock freshness, a double-pay path.
func (c *solanaChain) buildWithdrawalWorker(networkID uuid.UUID) (*solanaoutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled {
		return nil, nil
	}
	if c.cfg.Mode == config.ModeMainnet {
		return nil, errors.New(
			"SOLANA_OUTBOUND_ENABLED=true is refused on mainnet: ambiguous-send " +
				"recovery can double-pay (wall-clock freshness instead of a blockhash-horizon " +
				"absence proof) and no consolidation lane funds the treasury; mainnet Solana " +
				"runs deposit-only until the A0/A3 items in docs/V1-DEFINITION-OF-DONE.md land")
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
	// The signer derived its address from the key, the manager from the path; a
	// divergence would fail the chain_signer_bindings check at signing time.
	if address := mainWallet.GetAddress().String(); signer.Address() != address {
		return nil, fmt.Errorf(
			"Solana treasury signer holds %s but the wallet manager derived %s",
			signer.Address(), address)
	}
	// Its own client, not the scanner's: a send queued behind slot reads is a
	// transaction whose blockhash expires in the queue.
	node, err := solanaoutbound.NewNodeRPC(solana_client.NewRPC(c.nodeURL(), c.cfg.RPS), "")
	if err != nil {
		return nil, err
	}
	return solanaoutbound.NewWorker(store, node, signer, c.cfg.Outbound.WorkerConfig(networkID))
}

// canonicalReference is the CAIP-2 reference (first 32 characters of the
// genesis hash); the runtime verifies it against the node before provisioning.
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
	c.deps = d

	nodeURL := c.nodeURL()
	keyGen := wallet.NewSLIP10Ed25519KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase)
	rpcClient := solana_client.NewRPC(nodeURL, c.cfg.RPS)
	client := solana_client.NewSolana(rpcClient)

	c.manager = solana.NewWalletManager(keyGen, client, d.Repos, c.network())
	if err := c.manager.Init(); err != nil {
		return false, fmt.Errorf("initialize solana wallet manager: %w", err)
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
	// An unprovisioned bundle contributes no tasks rather than a partial
	// schedule; startup refuses that state (requireCanonical).
	if c.bundle == nil {
		return nil
	}
	out := c.bundle.Tasks()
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

// ValidateTasks proves canonical mode owns Solana's schedule exactly; a missing
// loop is a silent stall.
func (c *solanaChain) ValidateTasks(provided []tasks.Task) error {
	if !c.cfg.Canonical.Enabled {
		return nil
	}
	if c.bundle == nil {
		return errors.New("canonical Solana runtime is not provisioned")
	}
	expected := canonicalScannerTasks("solana", c.bundle.NetworkID().String())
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

// nodeURL returns the configured RPC URL, or the public endpoint for the
// active network when unset — mainnet-beta on mainnet, devnet on testnet.
func (c *solanaChain) nodeURL() string {
	if c.cfg.NodeUrl != "" {
		return c.cfg.NodeUrl
	}
	if c.network() == models.SolanaMainnet {
		return "https://api.mainnet-beta.solana.com"
	}
	return "https://api.devnet.solana.com"
}

// PublicAssetCapabilities reports what this process composed, never
// configuration: mainnet refuses the outbound and sweep workers outright, and
// the flags would then advertise lanes that do not exist. Token-2022 appears in
// neither entry: transfer hooks and fees mean the amount that arrives is not
// the amount sent, and a plan is built from the amount it expects to move.
func (c *solanaChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	// A startup that refused to pin a revision composed a split process; it
	// advertises nothing, whatever its scanner has since adopted.
	if c.bundle == nil || c.assetRevision == 0 {
		return nil
	}
	networkID := constants.GetSolanaBlockchainID(c.network())
	return []repositories.RuntimeAssetCapability{
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardNative,
			AllowlistRevision: c.assetRevision,
			// The scanner adopts console admissions in-process; the public API
			// must follow it or every asset on the network goes dark until a
			// restart the operator was told is no longer needed.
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
			// No SPL deposit: the associated token account must exist and be
			// rent-funded before a mint's tokens can arrive, and nothing here
			// creates one for a deposit wallet, so advertising it promises an
			// address guaranteed to reject the payment (G5 in
			// docs/V1-DEFINITION-OF-DONE.md).
			DepositEnabled: false,
			// The same worker signs both standards. Admission ANDs this with
			// the database flag, so leaving it false makes SPL withdrawals
			// unreachable however the operator configures the chain.
			WithdrawalEnabled: c.withdrawalWorker != nil,
		},
	}
}

// SweepSessionOpeners hands the console the lane's own session tick; nil when
// SOLANA_SWEEP_ENABLED is unset.
func (c *solanaChain) SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener {
	if c.sweepWorker == nil || c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]SweepSessionOpener{c.bundle.NetworkID(): c.sweepWorker}
}

// LiveRevisions hands the console the scanner's current allowlist revision,
// so an admission can report whether this process already decodes the token.
func (c *solanaChain) LiveRevisions() map[uuid.UUID]func() int64 {
	if c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]func() int64{c.bundle.NetworkID(): c.bundle.Revision}
}

// TokenDescribers hands the console an SPL describer over its own client to
// this deployment's node, as every other Solana lane has. Init is what
// configures the endpoint; nil before it guards the alternate composition
// roots that never called Init.
func (c *solanaChain) TokenDescribers() map[uuid.UUID]tokenmeta.Describer {
	if c.manager == nil {
		return nil
	}
	return map[uuid.UUID]tokenmeta.Describer{
		constants.GetSolanaBlockchainID(c.network()): solanatokenmeta.NewSPLDescriber(
			solana_client.NewRPC(c.nodeURL(), c.cfg.RPS)),
	}
}

var (
	_ PublicAssetCapabilityProvider = (*solanaChain)(nil)
	_ ActivationHookProvider        = (*solanaChain)(nil)
	_ SweepSessionOpenerProvider    = (*solanaChain)(nil)
	_ LiveRevisionProvider          = (*solanaChain)(nil)
	_ TokenDescriberProvider        = (*solanaChain)(nil)
)

// signerBinding is the custody identity this deployment signs Solana with; the
// keys are ed25519 but the path is BIP-44 shaped, which is what is recorded.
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

// ── The consolidation lane's configuration and custody boundary ────────────

const (
	// solanaSweepProviderID labels this lane's rows; distinct from the
	// withdrawal lane's "solana-jsonrpc" so an audit can tell which lane wrote one.
	solanaSweepProviderID = "solana-sweep-jsonrpc"

	// Both keys sign every Solana consolidation (treasury as fee payer, deposit
	// wallet as authority), so the reference labels distinguish them.
	solanaSweepSignerKeyReferenceLabel   = "solana-sweep-source"
	solanaSweepTreasuryKeyReferenceLabel = "solana-sweep-treasury"
	// solanaSweepSignerKeyVersion names the derivation contract, not the key.
	solanaSweepSignerKeyVersion = "solana-address-v1"
)

// resolveSolanaSweepPolicies validates the consolidation configuration and
// returns the policy set plus whether consolidation is on.
func resolveSolanaSweepPolicies(
	config evmsweep.SolanaSweepTaskConfig,
	policiesJSON string,
	reference string,
) (evmsweep.PolicySet, bool, error) {
	return resolveSweepPolicies(
		solanaSweepPolicyChain, config.Enabled, config.PollInterval, policiesJSON, reference,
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

// solanaEd25519KeyGenerator is the slice of the wallet package the resolver
// needs; an interface so a test can drive it without a mnemonic.
type solanaEd25519KeyGenerator interface {
	CreateEd25519PrivateKey(
		coinType uint32, account uint32, chain uint32, addressIndex uint32,
	) (ed25519.PrivateKey, error)
}

// registrySolanaSweepSourceSignerResolver derives the key for one Solana
// consolidation identity and returns it wrapped, never raw. It serves both
// roles (treasury fee payer and deposit-wallet authority); every call checks
// the derived address equals the one the identity carries.
type registrySolanaSweepSourceSignerResolver struct {
	blockchainID uuid.UUID
	keyGenerator solanaEd25519KeyGenerator
}

func newSolanaSweepSourceSignerResolver(
	blockchainID uuid.UUID,
	keyGenerator solanaEd25519KeyGenerator,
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

// ResolveSolanaSourceSigner validates the identity, derives the key, then
// compares the derived address against the recorded one: a re-pointed wallet
// index would otherwise sign for the wrong address, and the builder takes both
// accounts from the signers.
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
	// NewKeySigner derives the address from the key, so Address() has no error channel.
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
	// The reference records which key without revealing it and must be lowercase
	// throughout, so every component is a UUID or a number. No chain-id component:
	// Solana has none, and a zero would read as "chain zero".
	reference := fmt.Sprintf(
		"local://%s/%s/%s/%s/%s/%s/%d/%d",
		label,
		identity.BlockchainID,
		identity.ProjectID,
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

// validIdentity re-checks every field the resolver is entitled to check. The
// EIP-155 chain id must be zero: a non-zero value means an identity built for
// an EVM chain, whose signing path uses the chain id as a replay fence.
func (resolver *registrySolanaSweepSourceSignerResolver) validIdentity(
	identity evmsweep.SourceSignerIdentity,
) bool {
	return resolver != nil &&
		!nilEVMSweepResolverDependency(resolver.keyGenerator) &&
		validEVMSweepSignerRole(identity.Role) &&
		// The treasury is the main wallet, which is index 0 by construction.
		(identity.Role != evmsweep.SignerRoleTreasury || identity.WalletIndex == 0) &&
		identity.ProjectID != uuid.Nil &&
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
