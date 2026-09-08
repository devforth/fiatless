package chains

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/google/uuid"

	"fiatless/internal/applog"
	"fiatless/internal/chainsync/provisioning"
	tronsync "fiatless/internal/chainsync/tron"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/evmsweep"
	historytron "fiatless/internal/historybackfill/tron"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	tron_routes "fiatless/internal/routes/tron"
	"fiatless/internal/tasks"
	"fiatless/internal/tokenmeta"
	trontokenmeta "fiatless/internal/tokenmeta/tron"
	"fiatless/internal/tronoutbound"
	"fiatless/internal/walletallocation"
	"fiatless/internal/wallets/tron"
	tron_client "fiatless/pkg/blockchains/tron/client"
	tron_grpc "fiatless/pkg/blockchains/tron/client/grpc"
	"fiatless/pkg/services/tronscan"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type tronConfig struct {
	// Mode is injected from config.Config; it has no env tag.
	Mode       config.Mode
	Mnemonic   string `env:"TRON_WALLET_MNEMONIC"`
	Passphrase string `env:"TRON_WALLET_PASSPHRASE"`
	// NodeAddress has no static default: the endpoint depends on MODE; see nodeAddress().
	NodeAddress string  `env:"TRON_NODE_ADDRESS"`
	NodeTLS     bool    `env:"TRON_NODE_TLS, default=false"`
	NodeAPIKey  string  `env:"TRON_API_KEY"`
	RPS         float64 `env:"TRON_RPS, default=10"`

	// Tronscan is the discovery source of the bounded history lane: it answers
	// which blocks an address appears in; the node supplies every value that
	// reaches the ledger. TronscanBaseURL has no static default; see tronscanBaseURL().
	TronscanBaseURL string  `env:"TRONSCAN_BASE_URL"`
	TronscanAPIKey  string  `env:"TRONSCAN_API_KEY"`
	TronscanRPS     float64 `env:"TRONSCAN_RPS, default=5"`

	// Canonical is the only thing that ingests Tron; switching it off is refused.
	Canonical tronruntime.Config
	// CanonicalConfirmationsApproved restates, by value, the confirmation depth
	// mainnet may seed; see requireApprovedTronConfirmations.
	CanonicalConfirmationsApproved int64 `env:"TRON_CANONICAL_CONFIRMATIONS_APPROVED, default=0"`

	// Outbound requires the canonical runtime: an accepted send is settled by
	// the canonical scanner and nothing else.
	Outbound tronoutbound.TaskConfig

	// Sweep requires the canonical runtime too (settlement and fee posting) but,
	// unlike Outbound, is not required on mainnet: unswept balances are a cost
	// decision, not stuck customer money.
	Sweep evmsweep.TronSweepTaskConfig
	// SweepPoliciesJSON uses the same JSON shape and strict parser as EVM_SWEEP_POLICIES_JSON.
	SweepPoliciesJSON string `env:"TRON_SWEEP_POLICIES_JSON"`
}

type tronChain struct {
	cfg     tronConfig
	manager *tron.WalletManager
	deps    Deps

	// node is the error-returning canonical view of the gRPC client. bundle is
	// the composed canonical runtime, non-nil only after a successful Provision.
	node   *tronsync.NodeRPC
	bundle *tronruntime.Bundle

	// grpcClient is retained for the outbound lane, which needs the raw
	// broadcast call the ingestion view does not expose.
	grpcClient       *tron_grpc.TronClient
	withdrawalWorker *tronoutbound.Worker
	sweepWorker      *evmsweep.TronSweepWorker

	// sweepAssetKeys are the asset keys the composed policy names; the published
	// sweep capability is ANDed with membership.
	sweepAssetKeys []string

	// assetRevision is the allowlist revision every decoder this process
	// composed is pinned to; see pinAssetRevision.
	assetRevision int64
}

func (c *tronChain) Name() string { return "Tron" }

func (c *tronChain) Config() any { return &c.cfg }

func (c *tronChain) ApplyProcessMode(mode config.Mode) error {
	return applyProcessMode(&c.cfg.Mode, mode, c.Name())
}

func (c *tronChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{constants.GetTronBlockchainID(c.network())}
}

func (c *tronChain) Init(d Deps) (bool, error) {
	if err := c.ApplyProcessMode(d.Mode); err != nil {
		return false, err
	}
	if c.cfg.Mnemonic == "" {
		return false, nil
	}
	c.deps = d

	// Before the dial: NewTronClient attaches the API key to every call as gRPC
	// metadata, so an insecure channel has already put the credential on the wire.
	if err := tronTransportGate(
		c.cfg.Mode, c.nodeAddress(), c.cfg.NodeTLS, c.cfg.NodeAPIKey,
	); err != nil {
		return false, err
	}

	grpcClient, err := tron_grpc.NewTronClient(c.nodeAddress(), c.cfg.RPS, c.cfg.NodeTLS, c.cfg.NodeAPIKey)
	if err != nil {
		return false, fmt.Errorf("create tron grpc client: %w", err)
	}
	client := tron_client.NewTron(grpcClient)
	c.node = tronsync.NewNodeRPC(grpcClient)
	c.grpcClient = grpcClient

	c.manager = tron.NewWalletManager(wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase), client, d.Repos, c.network())
	if err := c.manager.Init(); err != nil {
		return false, fmt.Errorf("initialize tron wallet manager: %w", err)
	}
	return true, nil
}

// Provision composes and provisions the canonical Tron runtime. It runs after
// Init and before any worker starts, and is idempotent. Fail-closed: an
// unprovisionable runtime aborts startup rather than running with no ingestion.
func (c *tronChain) Provision(ctx context.Context) error {
	if !c.cfg.Canonical.Enabled {
		return requireCanonical(
			"Tron", c.cfg.Canonical.Enabled, "TRON_CANONICAL_ENABLED")
	}
	if c.node == nil {
		return fmt.Errorf("canonical Tron runtime requires an initialized node client")
	}
	if err := requireApprovedTronConfirmations(
		c.cfg.Mode, c.cfg.Canonical.RequiredConfirmations,
		c.cfg.CanonicalConfirmationsApproved,
	); err != nil {
		return err
	}
	config := c.cfg.Canonical
	if config.Owner == "" {
		config.Owner = "fiatless-tron"
	}
	signer, err := c.signerBinding()
	if err != nil {
		return err
	}
	// Read before the first loader composes; every lane selects its assets
	// between this read and the one at the end of Provision.
	revisionBefore, err := newestActivatedAllowlistRevision(
		ctx, c.deps.DB, constants.GetTronBlockchainID(c.network()))
	if err != nil {
		return err
	}
	bundle, err := tronruntime.New(c.deps.DB, c.node, tronruntime.Network{
		BlockchainID:     constants.GetTronBlockchainID(c.network()),
		Reference:        c.canonicalReference(),
		Signer:           signer,
		HistoryDiscovery: c.historyDiscovery(),
		// The sweep lane's claim queries require chain_asset_states.sweep_enabled
		// and nothing else sets it; deriving it from the operator's switch keeps
		// the flag and the lane in agreement.
		SweepEnabled: c.cfg.Sweep.Enabled,
	}, config)
	if err != nil {
		return fmt.Errorf("compose canonical Tron runtime: %w", err)
	}
	if bundle == nil {
		return nil
	}
	if err := bundle.Provision(ctx); err != nil {
		return fmt.Errorf("provision canonical Tron runtime: %w", err)
	}

	worker, err := c.buildWithdrawalWorker(bundle.NetworkID())
	if err != nil {
		return fmt.Errorf("compose canonical Tron withdrawal worker: %w", err)
	}
	sweeper, err := c.buildSweepWorker(bundle)
	if err != nil {
		return fmt.Errorf("compose canonical Tron sweep worker: %w", err)
	}
	c.bundle = bundle
	c.withdrawalWorker = worker
	c.sweepWorker = sweeper

	revisionAfter, err := newestActivatedAllowlistRevision(ctx, c.deps.DB, bundle.NetworkID())
	if err != nil {
		return err
	}
	pinned, err := pinAssetRevision("Tron", revisionBefore, revisionAfter)
	if err != nil {
		return err
	}
	c.assetRevision = pinned
	return nil
}

// buildSweepWorker composes the Tron sweep lane; (nil, nil) when
// TRON_SWEEP_ENABLED is unset. Unlike the withdrawal worker there is no mainnet
// requirement: unswept balances are a cost decision, not stuck customer money.
func (c *tronChain) buildSweepWorker(
	bundle *tronruntime.Bundle,
) (*evmsweep.TronSweepWorker, error) {
	networkID := bundle.NetworkID()
	reference := c.canonicalReference()
	policies, enabled, err := resolveTronSweepPolicies(
		c.cfg.Sweep, c.cfg.SweepPoliciesJSON, reference,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve Tron sweep configuration: %w", err)
	}
	if !enabled {
		return nil, nil
	}
	if c.grpcClient == nil {
		return nil, errors.New("Tron sweeping requires an initialized node client")
	}
	// Provisioning sets sweep_enabled from TRON_SWEEP_ENABLED, so this normally
	// passes; it catches an asset quarantined afterwards, which would otherwise
	// silence the lane rather than stop it.
	if err := assertSweepableAssets(
		c.deps.DB, networkID, "Tron", "TRON_SWEEP_ENABLED"); err != nil {
		return nil, err
	}
	// The converse: every asset carrying the capability must be one this process
	// can plan, or an operator's `enable-asset -sweep` on a token the policy does
	// not name is a permanent, silent skip advertised as consolidation.
	if err := refuseUnpolicedSweepAssets(
		c.deps.DB, networkID, "Tron", "TRON_SWEEP_POLICIES_JSON",
		policies.AssetKeys(evmsweep.TronProfile.Namespace, reference),
	); err != nil {
		return nil, err
	}
	// The same set the guard checked is what may be advertised.
	c.sweepAssetKeys = policies.AssetKeys(evmsweep.TronProfile.Namespace, reference)
	// Checked on the bundle parameter, not on c.bundle, which Provision assigns
	// only after this returns. Without a composed history lane no wallet ever
	// leaves history_sync_status = 'pending' and the lane claims nothing.
	if err := tronSweepHistoryGate(bundle.ActivationHook()); err != nil {
		return nil, err
	}
	config := c.cfg.Sweep

	node, err := evmsweep.NewTronSweepNode(c.grpcClient)
	if err != nil {
		return nil, err
	}
	observation, err := evmsweep.NewTronObservationNetwork(
		networkID, reference, tronSweepProviderID, node,
	)
	if err != nil {
		return nil, err
	}
	// The fee policy digest is derived from the fee model, not configured; see
	// evmsweep.TronFeePolicyDigest.
	planning, err := evmsweep.NewTronPlanningNetwork(
		networkID, reference, tronSweepProviderID, node,
		evmsweep.TronFeePolicyDigest(),
	)
	if err != nil {
		return nil, err
	}

	store, err := evmsweep.NewStore(c.deps.DB, policies)
	if err != nil {
		return nil, err
	}
	resolver, err := NewTronSweepSourceSignerResolver(
		networkID, wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase),
	)
	if err != nil {
		return nil, err
	}
	executions, err := evmsweep.NewTronExecutionStore(c.deps.DB, policies, resolver)
	if err != nil {
		return nil, err
	}
	// The broadcaster is a separate value: TronSweepNode cannot broadcast by
	// construction, so an observation or fee-quote path cannot move money.
	return evmsweep.NewTronSweepWorker(
		store, executions, observation, planning,
		tronoutbound.NewNodeRPC(c.grpcClient), config.WorkerConfig(),
	)
}

// buildWithdrawalWorker binds the treasury key and the node's broadcast call to
// the durable outbound state machine; (nil, nil) when switched off. Mainnet is
// refused while the A0 defect in docs/V1-DEFINITION-OF-DONE.md stands: a send
// that lands while the node reports it ambiguously strands the withdrawal in
// `signing` forever, since settlement only rescues broadcast/confirming.
func (c *tronChain) buildWithdrawalWorker(networkID uuid.UUID) (*tronoutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled {
		return nil, nil
	}
	if c.cfg.Mode == config.ModeMainnet {
		return nil, errors.New(
			"TRON_OUTBOUND_ENABLED=true is refused on mainnet: a landed-but-ambiguous send " +
				"strands the withdrawal in signing forever (no exact-hash adoption); mainnet " +
				"Tron runs deposit-only until the A0 items in docs/V1-DEFINITION-OF-DONE.md land")
	}
	if c.grpcClient == nil {
		return nil, errors.New("Tron withdrawals require an initialized node client")
	}
	if err := tasks.ValidatePollInterval(
		"TRON_OUTBOUND_POLL_INTERVAL", c.cfg.Outbound.PollInterval); err != nil {
		return nil, err
	}
	store, err := tronoutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, err
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("load Tron treasury wallet: %w", err)
	}
	signer, err := tronoutbound.NewKeySigner(mainWallet.GetPrivateKey())
	if err != nil {
		return nil, err
	}
	return tronoutbound.NewWorker(
		store, tronoutbound.NewNodeRPC(c.grpcClient), signer,
		c.cfg.Outbound.WorkerConfig(networkID))
}

// ValidateTasks proves canonical mode owns Tron's schedule exactly: an
// unexpected loop double-counts money, a missing one stalls silently.
func (c *tronChain) ValidateTasks(provided []tasks.Task) error {
	if !c.cfg.Canonical.Enabled {
		return nil
	}
	if c.bundle == nil || !c.bundle.Ready() {
		return errors.New("canonical Tron runtime is not provisioned")
	}
	expected := canonicalScannerTasks("tron", c.bundle.NetworkID().String())
	if history := c.bundle.HistoryTask(); history != nil {
		expected = append(expected, history.Name)
	}
	// Both lanes name their own loops; restating them here is how one goes missing.
	if c.withdrawalWorker != nil {
		expected = append(expected, c.withdrawalWorker.TaskNames(c.cfg.Outbound)...)
	}
	if c.sweepWorker != nil {
		expected = append(expected, c.sweepWorker.TaskNames(c.cfg.Sweep)...)
	}
	return validateCanonicalTaskCoverage("Tron", provided, expected)
}

// canonicalReference maps the mode to the CAIP-2 reference. It is written to an
// immutable runtime-identity row, so a wrong value is not correctable in place.
func (c *tronChain) canonicalReference() string {
	if c.network() == models.TronMainnet {
		return tronruntime.MainnetReference
	}
	return tronruntime.NileReference
}

func (c *tronChain) RegisterRoutes(router *routes.Router) {
	// No chain-specific create-wallet route; see evmChain.RegisterRoutes.
	tron_routes.NewHandler(c.manager, c.deps.Repos, c.network(), c.deps.Scheduler).Register(router)
}

func (c *tronChain) DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error) {
	networkID := constants.GetTronBlockchainID(c.network())
	allocator, err := walletallocation.NewManagerAllocator(
		networkID,
		"tron_base58check",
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

func (c *tronChain) network() models.TronNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.TronMainnet
	}
	return models.TronTestnetNile
}

// nodeAddress returns the configured gRPC endpoint, or the public TronGrid
// endpoint for the active network when unset.
func (c *tronChain) nodeAddress() string {
	if c.cfg.NodeAddress != "" {
		return c.cfg.NodeAddress
	}
	if c.network() == models.TronMainnet {
		return "grpc.trongrid.io:50051"
	}
	return "grpc.nile.trongrid.io:50051"
}

// tronscanBaseURL returns the configured Tronscan base, or the public host for
// the active network when unset; mainnet and Nile are different deployments.
func (c *tronChain) tronscanBaseURL() string {
	if c.cfg.TronscanBaseURL != "" {
		return c.cfg.TronscanBaseURL
	}
	if c.network() == models.TronMainnet {
		return "https://apilist.tronscanapi.com"
	}
	return "https://nileapi.tronscan.org"
}

func (c *tronChain) Tasks() []tasks.Task {
	// An unprovisioned bundle contributes no tasks rather than a partial
	// schedule; startup refuses that state (requireCanonical).
	if c.bundle == nil {
		return nil
	}
	out := c.bundle.Tasks()
	if c.withdrawalWorker != nil {
		out = append(out, c.withdrawalWorker.Tasks(c.cfg.Outbound)...)
	}
	if history := c.bundle.HistoryTask(); history != nil {
		out = append(out, *history)
	}
	if c.sweepWorker != nil {
		out = append(out, c.sweepWorker.Tasks(c.cfg.Sweep)...)
	}
	return out
}

// signerBinding is the custody identity this deployment signs Tron with. The
// address and path come from the same manager the outbound lane signs through:
// chain_signer_bindings is immutable, so a path that does not produce the
// recorded address is a permanent misstatement of where the treasury is.
func (c *tronChain) signerBinding() (*provisioning.SignerBinding, error) {
	if c.manager == nil {
		return nil, errors.New("Tron custody binding requires an initialized wallet manager")
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("derive the Tron treasury address: %w", err)
	}
	return &provisioning.SignerBinding{
		Profile:            localSignerProfile,
		DerivationScheme:   "bip44",
		CoinType:           utils.TronCoinType,
		MainAddress:        mainWallet.GetAddress().String(),
		MainDerivationPath: c.manager.MainDerivationPath(),
		Mainnet:            c.cfg.Mode == config.ModeMainnet,
		ChangeReason:       "initial Tron custody binding",
	}, nil
}

// historyDiscovery builds the Tronscan source the bounded history lane walks,
// on its own client so no other lane shares its rate limiter. Returns nil
// without a base URL; Provision then refuses a Tron sweep lane, so the
// consequence is reported rather than discovered as an idle lane.
func (c *tronChain) historyDiscovery() historytron.Discovery {
	base := c.tronscanBaseURL()
	if strings.TrimSpace(base) == "" {
		return nil
	}
	client := tronscan.NewClient(base, c.cfg.TronscanAPIKey, c.cfg.TronscanRPS, nil)
	discovery, err := historytron.NewTronscanDiscovery(client)
	if err != nil {
		applog.L().Warn("tron history discovery disabled", "err", err)
		return nil
	}
	return discovery
}

// ActivationHook contributes the H-freezing history enqueuer to wallet
// allocation, satisfying chains.ActivationHookProvider.
func (c *tronChain) ActivationHook() walletallocation.ActivationHook {
	if c.bundle == nil {
		return nil
	}
	return c.bundle.ActivationHook()
}

// PublicAssetCapabilities reports what this process composed, never
// configuration: mainnet refuses the outbound worker outright, and restating
// the switch would queue payouts nothing can claim. The bundle field is the
// deposit signal because Tasks() reads the same field, so what is advertised
// and what is scheduled cannot disagree. Both standards appear because the
// decoder binds native and TRC-20 and tronoutbound's claim query admits both.
func (c *tronChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	// A startup that refused to pin a revision composed a split process; it
	// advertises nothing, whatever its scanner has since adopted.
	if c.bundle == nil || c.assetRevision == 0 {
		return nil
	}
	networkID := constants.GetTronBlockchainID(c.network())
	capabilities := make([]repositories.RuntimeAssetCapability, 0, 2)
	for _, standard := range []models.AssetStandard{
		models.AssetStandardNative,
		models.AssetStandardTronTRC20,
	} {
		capabilities = append(capabilities, repositories.RuntimeAssetCapability{
			NetworkID:         networkID,
			Standard:          standard,
			AllowlistRevision: c.assetRevision,
			// The scanner adopts console admissions in-process; the public API
			// must follow it or every asset on the network goes dark until a
			// restart the operator was told is no longer needed.
			LiveRevision:      c.bundle.Revision,
			DepositEnabled:    true,
			WithdrawalEnabled: c.withdrawalWorker != nil,
			SweepEnabled:      c.sweepWorker != nil,
			SweepAssetKeys:    c.sweepAssetKeys,
		})
	}
	return capabilities
}

// LiveRevisions hands the console the scanner's current allowlist revision,
// so an admission can report whether this process already decodes the token.
func (c *tronChain) LiveRevisions() map[uuid.UUID]func() int64 {
	if c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]func() int64{c.bundle.NetworkID(): c.bundle.Revision}
}

// SweepSessionOpeners hands the console the lane's own session tick; nil when
// TRON_SWEEP_ENABLED is unset.
func (c *tronChain) SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener {
	if c.sweepWorker == nil || c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]SweepSessionOpener{c.bundle.NetworkID(): c.sweepWorker}
}

// TokenDescribers hands the console a TRC-20 describer over this process's
// own node connection. Init dials the client before the chain joins a.Chains,
// so by the time the router asks it is set; nil guards the alternate
// composition roots that never called Init.
func (c *tronChain) TokenDescribers() map[uuid.UUID]tokenmeta.Describer {
	if c.grpcClient == nil {
		return nil
	}
	return map[uuid.UUID]tokenmeta.Describer{
		constants.GetTronBlockchainID(c.network()): trontokenmeta.NewTRC20Describer(c.grpcClient.GetRawClient()),
	}
}

var (
	_ ActivationHookProvider        = (*tronChain)(nil)
	_ PublicAssetCapabilityProvider = (*tronChain)(nil)
	_ SweepSessionOpenerProvider    = (*tronChain)(nil)
	_ TokenDescriberProvider        = (*tronChain)(nil)
)

// tronSolidifiedConfirmations is Tron's own solidification depth: the SR set
// signs a block solid after 19 confirmations, and below that a block can still
// be forked away by consensus. It is the floor an operator may approve, not a default.
const tronSolidifiedConfirmations = 19

// requireApprovedTronConfirmations refuses a mainnet Tron runtime whose
// confirmation depth nobody approved: provisioning seeds
// TRON_CANONICAL_CONFIRMATIONS into an immutable policy revision, so a struct
// tag default must not decide it. The approval restates the value rather than
// being a boolean, so it becomes false the moment the depth moves.
func requireApprovedTronConfirmations(mode config.Mode, required, approved int64) error {
	if mode != config.ModeMainnet {
		return nil
	}
	if approved <= 0 {
		return fmt.Errorf(
			"mainnet TRON_CANONICAL_ENABLED requires an explicit "+
				"TRON_CANONICAL_CONFIRMATIONS_APPROVED=%d restating "+
				"TRON_CANONICAL_CONFIRMATIONS; refusing to seed an immutable "+
				"confirmation policy no operator approved", required)
	}
	if approved != required {
		return fmt.Errorf(
			"TRON_CANONICAL_CONFIRMATIONS_APPROVED=%d does not match "+
				"TRON_CANONICAL_CONFIRMATIONS=%d: the approval must restate the "+
				"depth actually seeded, and the policy revision is immutable once "+
				"written", approved, required)
	}
	if required < tronSolidifiedConfirmations {
		return fmt.Errorf(
			"TRON_CANONICAL_CONFIRMATIONS=%d is below Tron's solidification depth "+
				"of %d: a block that shallow can still be forked away by consensus, "+
				"so mainnet may not treat it as confirmed",
			required, tronSolidifiedConfirmations)
	}
	return nil
}

// tronTransportGate refuses the two gRPC transports that leak. TRON-PRO-API-KEY
// is attached to every call as metadata, so an insecure channel puts it on the
// wire in cleartext in every mode. On mainnet a public endpoint requires TLS:
// signed sweeps and withdrawals would otherwise cross the internet in the
// clear, where an observer sees the transaction before the network does. The
// host classification is literal: only a loopback name or a private/loopback
// IP literal counts as local, so DNS never decides and a wrong guess only ever
// asks for TLS.
func tronTransportGate(mode config.Mode, address string, useTLS bool, apiKey string) error {
	if strings.TrimSpace(apiKey) != "" && !useTLS {
		return errors.New(
			"TRON_API_KEY is set with TRON_NODE_TLS=false: the key is sent as " +
				"TRON-PRO-API-KEY metadata on every call and an insecure gRPC channel " +
				"puts it on the wire in cleartext. Set TRON_NODE_TLS=true, or clear " +
				"TRON_API_KEY if the node needs no credential")
	}
	if mode != config.ModeMainnet || useTLS || !publicTronEndpoint(address) {
		return nil
	}
	return fmt.Errorf(
		"mainnet Tron endpoint %q requires TRON_NODE_TLS=true: signed transactions "+
			"would otherwise be broadcast over plaintext gRPC to a public host",
		address)
}

// publicTronEndpoint reports whether a configured gRPC target is off-host. Only
// a loopback name or a private/loopback IP literal counts as local; anything
// else, including an unresolvable name, is treated as public.
func publicTronEndpoint(address string) bool {
	host := strings.TrimSpace(address)
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return true
	}
	if strings.EqualFold(host, "localhost") ||
		strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return false
	}
	parsed, err := netip.ParseAddr(host)
	if err != nil {
		return true
	}
	parsed = parsed.Unmap()
	return !parsed.IsLoopback() && !parsed.IsPrivate() &&
		!parsed.IsLinkLocalUnicast() && !parsed.IsUnspecified()
}

// tronSweepHistoryGate refuses a consolidation lane whose wallets can never
// become claimable: the claim query selects only deposit wallets at
// history_sync_status = 'completed', which only the history backfill advances.
func tronSweepHistoryGate(hook walletallocation.ActivationHook) error {
	if hook == nil {
		return errors.New(
			"TRON_SWEEP_ENABLED=true but no Tron history lane is composed: the sweep lane " +
				"selects only deposit wallets at history_sync_status='completed', and only the " +
				"history backfill advances that. Configure TRONSCAN_BASE_URL so wallet history " +
				"can be imported")
	}
	return nil
}
