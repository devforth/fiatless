package chains

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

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
	tron_routes "fiatless/internal/routes/tron"
	"fiatless/internal/tasks"
	"fiatless/internal/tronoutbound"
	"fiatless/internal/walletallocation"
	"fiatless/internal/wallets/tron"
	"fiatless/internal/walletsync"
	tron_sync "fiatless/internal/walletsync/tron"
	tron_client "fiatless/pkg/blockchains/tron/client"
	tron_grpc "fiatless/pkg/blockchains/tron/client/grpc"
	"fiatless/pkg/services/tronscan"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type tronConfig struct {
	// Mode is injected from config.Config before any network-derived value is
	// read. It deliberately has no env tag: MODE has one process-wide owner.
	Mode       config.Mode
	Mnemonic   string `env:"TRON_WALLET_MNEMONIC"`
	Passphrase string `env:"TRON_WALLET_PASSPHRASE"`
	// NodeAddress has no static default: the right gRPC endpoint depends on
	// MODE, so it is resolved per network in nodeAddress().
	NodeAddress string  `env:"TRON_NODE_ADDRESS"`
	NodeTLS     bool    `env:"TRON_NODE_TLS, default=false"`
	NodeAPIKey  string  `env:"TRON_API_KEY"`
	RPS         float64 `env:"TRON_RPS, default=10"`

	// Wallet history sync (internal/walletsync) through the Tronscan API.
	WalletSyncEnabled bool `env:"TRON_WALLET_SYNC_ENABLED, default=false"`
	// TronscanBaseURL has no static default: mainnet and Nile have different
	// Tronscan hosts, so it is resolved per network in tronscanBaseURL().
	TronscanBaseURL   string  `env:"TRONSCAN_BASE_URL"`
	TronscanAPIKey    string  `env:"TRONSCAN_API_KEY"`
	TronscanRPS       float64 `env:"TRONSCAN_RPS, default=5"`
	TronscanPageSize  int     `env:"TRONSCAN_PAGE_SIZE, default=50"`
	TronscanMaxPages  int     `env:"TRONSCAN_MAX_PAGES_PER_RUN, default=5"`
	TronscanOverlapMS int64   `env:"TRONSCAN_OVERLAP_MS, default=300000"`

	// Canonical Tron runtime (internal/chainsync/tron/runtime). Default OFF.
	// When enabled the chain composes the canonical live/confirmation/watchdog
	// lane over the shared machinery in chainsync/scan, and the legacy block
	// parser must not also run: two writers on one network would double-count.
	Canonical tronruntime.Config
	// CanonicalConfirmationsApproved is the operator restating, by value, the
	// confirmation depth mainnet is allowed to seed. See
	// requireApprovedTronConfirmations for why a restatement and not a boolean.
	CanonicalConfirmationsApproved int64 `env:"TRON_CANONICAL_CONFIRMATIONS_APPROVED, default=0"`

	// Outbound is the durable Tron withdrawal lane. It requires the canonical
	// runtime, because an accepted send is settled by the canonical scanner and
	// by nothing else.
	Outbound tronoutbound.TaskConfig

	// Sweep is the durable Tron sweep lane: deposit wallets are swept to the
	// treasury. Like Outbound it requires the canonical runtime, because a sweep
	// is settled by the canonical scanner and its fee is posted by canonical
	// ingestion. Unlike Outbound it is NOT required on mainnet -- a deployment
	// that never sweeps merely leaves balances on deposit addresses, which is a
	// cost decision, not stuck customer money.
	Sweep evmsweep.TronSweepTaskConfig
	// SweepPolicies is the per-asset sweep policy, in the same JSON shape
	// EVM_SWEEP_POLICIES_JSON uses. It is parsed by the shared strict parser so
	// the two chains cannot drift into different policy dialects.
	SweepPoliciesJSON string `env:"TRON_SWEEP_POLICIES_JSON"`
}

type tronChain struct {
	cfg     tronConfig
	manager *tron.WalletManager
	deps    Deps

	engine *walletsync.Engine
	source walletsync.Source

	// node is the error-returning canonical view of the gRPC client. bundle is
	// the composed canonical runtime, non-nil only after a successful Provision.
	node   *tronsync.NodeRPC
	bundle *tronruntime.Bundle

	// grpcClient is retained for the outbound lane, which needs the raw
	// broadcast call the ingestion view deliberately does not expose.
	grpcClient       *tron_grpc.TronClient
	withdrawalWorker *tronoutbound.Worker
	sweepWorker      *evmsweep.TronSweepWorker

	// sweepAssetKeys are the asset keys the composed policy names on this network.
	// The published sweep capability is ANDed with membership of this set, so a
	// gate opened on an asset no policy covers is not advertised while it waits
	// for the restart that refuses it.
	sweepAssetKeys []string

	// assetRevision is the immutable allowlist revision every decoder this
	// process composed for Tron is pinned to. Published with the capability; see
	// pinAssetRevision.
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

	// Before the dial, never after: NewTronClient attaches the API key to every
	// call as gRPC metadata, so a client built on an insecure channel has already
	// decided to put the credential on the wire.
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
	c.initWalletSync(d)
	return true, nil
}

// Provision composes and provisions the canonical Tron runtime when
// TRON_CANONICAL_ENABLED is set. It runs after Init and before any worker
// starts, satisfying chains.Provisioner, and is idempotent.
//
// Fail-closed: a configured-but-unprovisionable runtime aborts startup rather
// than falling back to the legacy parser, because the two disagree about what a
// deposit is and running both would double-count.
func (c *tronChain) Provision(ctx context.Context) error {
	if !c.cfg.Canonical.Enabled {
		return requireCanonicalOnMainnet(
			"Tron", c.cfg.Mode, c.cfg.Canonical.Enabled, "TRON_CANONICAL_ENABLED")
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
	// Read before the first loader composes. The live runtime, the bounded
	// history discovery, the withdrawal lane and the consolidation lane all
	// select their assets between this read and the one at the end of Provision.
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
		// The sweep lane's claim queries require chain_asset_states.sweep_enabled,
		// and nothing else in the system sets it. Deriving it from the operator's
		// own switch is what stops TRON_SWEEP_ENABLED=true from starting a lane
		// that consolidates nothing.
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

// buildSweepWorker composes the durable Tron sweep lane. It returns (nil, nil)
// when TRON_SWEEP_ENABLED is unset, which is the default.
//
// Unlike the withdrawal worker there is no mainnet requirement. A deployment that
// never sweeps leaves balances sitting on deposit addresses -- a cost and
// operational choice, not stuck customer money -- so refusing to start would be
// imposing a policy rather than preventing a fault.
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
	// The lane's own claim query requires an active asset with sweep_enabled.
	// Provisioning sets that from TRON_SWEEP_ENABLED, so this normally passes —
	// it catches the asset being quarantined afterwards, which would otherwise
	// turn the lane silent rather than stopping it.
	if err := assertSweepableAssets(
		c.deps.DB, networkID, "Tron", "TRON_SWEEP_ENABLED"); err != nil {
		return nil, err
	}
	// And the converse: every asset that CARRIES the capability must be one this
	// process can plan. Without this an operator's `enable-asset -sweep` on a token
	// TRON_SWEEP_POLICIES_JSON does not name is permanent and silent — the planner
	// resolves no policy for it and skips it, while the merchant API advertises
	// consolidation for it. Ran on EVM only until this landed.
	if err := refuseUnpolicedSweepAssets(
		c.deps.DB, networkID, "Tron", "TRON_SWEEP_POLICIES_JSON",
		policies.AssetKeys(evmsweep.TronProfile.Namespace, reference),
	); err != nil {
		return nil, err
	}
	// Kept for PublicAssetCapabilities: the same set the guard just checked the
	// database against is what may be advertised.
	c.sweepAssetKeys = policies.AssetKeys(evmsweep.TronProfile.Namespace, reference)
	// The SECOND precondition, and it cannot currently be satisfied.
	//
	// nextReservableItem requires deposit.history_sync_status = 'completed'
	// (evmsweep/tron_worker.go). The only writer of that value is
	// historybackfill, which ships an adapter for EVM and nothing else — Tron's
	// runtime registers no ActivationHookProvider, so its deposit wallets are
	// created 'pending' and stay there. Every wallet is therefore invisible to
	// the lane forever.
	//
	// This refuses rather than warns because the alternative is worse than doing
	// nothing: with sweep_enabled set by provisioning, the database would show
	// the lane fully configured while it consolidated nothing. A silent no-op
	// that LOOKS correct is harder to diagnose than one that never started.
	//
	// The adapter now exists, so this is no longer a permanent refusal — it is a
	// configuration one. Without a Tronscan base URL no history lane composes,
	// no wallet leaves history_sync_status = 'pending', and the sweep lane can
	// never claim one.
	// Checked on the bundle PARAMETER, not on c.bundle. Provision assigns
	// c.bundle only after this function returns, so a field read here is nil on
	// every fresh provision — which is exactly what happened: the gate refused
	// the lane even when Tronscan was fully configured, fail-closed but
	// unstartable, with no positive test to say so. Taking the bundle as a
	// parameter makes that ordering mistake unrepresentable.
	if err := tronSweepHistoryGate(bundle.ActivationHook()); err != nil {
		return nil, err
	}
	config := c.cfg.Sweep
	if config.Owner == "" {
		config.Owner = "fiatless-tron-sweep"
	}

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
	// The fee policy digest is DERIVED from the fee model, not configured. See
	// evmsweep.TronFeePolicyDigest for why a configured one would go stale
	// against the constants it claims to describe.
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
	// The broadcaster is a SEPARATE value from the node above, and deliberately
	// so: TronSweepNode cannot broadcast by construction, which is what stops an
	// observation or fee-quote path from moving money even by mistake.
	return evmsweep.NewTronSweepWorker(
		store, executions, observation, planning,
		tronoutbound.NewNodeRPC(c.grpcClient), config.WorkerConfig(),
	)
}

// buildWithdrawalWorker binds the treasury key and the node's broadcast call to
// the durable outbound state machine. It returns (nil, nil) when Tron
// withdrawals are switched off, which is the default.
//
// Mainnet is refused OUTRIGHT while the lane's A0 defect stands (see
// docs/V1-DEFINITION-OF-DONE.md): a send that lands on chain while the node
// reports it ambiguously strands the withdrawal in `signing` forever —
// settlement only rescues broadcast/confirming — freezing customer money
// until manual surgery. Deposit-only mainnet is allowed (Tron's sweep lane
// composes independently of outbound). The refusal is removed in the same
// commit that lands Tron's exact-hash adoption.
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
	owner := c.cfg.Outbound.Owner
	if owner == "" {
		owner = "fiatless-tron-outbound"
	}
	return tronoutbound.NewWorker(
		store, tronoutbound.NewNodeRPC(c.grpcClient), signer,
		tronoutbound.WorkerConfig{
			Owner: owner, NetworkIDs: []uuid.UUID{networkID},
			LeaseDuration:    c.cfg.Outbound.LeaseDuration,
			ExpirationWindow: c.cfg.Outbound.ExpirationWindow,
			MaximumFeeSun:    big.NewInt(c.cfg.Outbound.MaximumFeeSun),
			FeeLimitSun:      c.cfg.Outbound.FeeLimitSun,
			RetryDelay:       c.cfg.Outbound.RetryDelay,
			ProviderID:       "tron-grpc",
		})
}

// ValidateTasks proves that canonical mode owns Tron's schedule exactly. The
// hazard it exists to catch is the legacy block parser or the Tronscan wallet
// sync still being scheduled beside the canonical scanner: all three write
// deposits for the same network on different models, so any overlap
// double-counts real money.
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
	// Both lanes name their own loops. Restating them here is how one goes
	// missing: this check listed only broadcast and recovery while the
	// withdrawal lane grew a settlement loop, which would have refused every
	// canonical Tron start the moment withdrawals were switched on.
	if c.withdrawalWorker != nil {
		expected = append(expected, c.withdrawalWorker.TaskNames(c.cfg.Outbound)...)
	}
	if c.sweepWorker != nil {
		expected = append(expected, evmsweep.TronSweepTaskNames()...)
	}
	return validateCanonicalTaskCoverage("Tron", provided, expected)
}

// canonicalReference maps the process mode's Tron network to its CAIP-2
// reference. It is written to an immutable runtime-identity row, so a wrong
// value is not correctable in place.
func (c *tronChain) canonicalReference() string {
	if c.network() == models.TronMainnet {
		return tronruntime.MainnetReference
	}
	return tronruntime.NileReference
}

// initWalletSync builds the Tronscan history source for this Tron blockchain
// when TRON_WALLET_SYNC_ENABLED is set.
func (c *tronChain) initWalletSync(d Deps) {
	if !c.cfg.WalletSyncEnabled {
		return
	}
	trxTokenID, err := uuid.Parse(constants.GetTRXTokenID(c.network()))
	if err != nil {
		applog.L().Warn("tron wallet sync disabled: bad TRX token id", "err", err)
		return
	}
	c.engine = walletsync.NewEngine(d.Repos, walletsync.DefaultLimits())
	client := tronscan.NewClient(c.tronscanBaseURL(), c.cfg.TronscanAPIKey, c.cfg.TronscanRPS, nil)
	manager := c.manager
	c.source = tron_sync.NewSource(
		constants.GetTronBlockchainID(c.network()),
		trxTokenID,
		func() ([]string, error) { return tronWalletAddresses(manager) },
		client,
		d.Repos,
		tron_sync.Config{
			OverlapMS: c.cfg.TronscanOverlapMS,
			PageSize:  c.cfg.TronscanPageSize,
			MaxPages:  c.cfg.TronscanMaxPages,
		},
	)
}

// tronWalletAddresses lists the manager's wallets in base58 ledger form — the
// exact strings the block scanner writes to transactions.to_address.
func tronWalletAddresses(manager *tron.WalletManager) ([]string, error) {
	addrs, err := manager.GetAllAddresses()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(addrs))
	for i := range addrs {
		out = append(out, addrs[i].String())
	}
	return out, nil
}

func (c *tronChain) RegisterRoutes(router *mux.Router) {
	var backfill tron_routes.WalletBackfillTrigger
	if c.engine != nil {
		backfill = c.scheduleBackfill
	}
	tron_routes.NewHandler(c.manager, c.deps.Repos, c.network(), c.deps.Scheduler, c.deps.TaskFactory, backfill).Register(router)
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

// scheduleBackfill launches the one-time history download for a freshly
// created Tron wallet. Best-effort: on failure the recurring sync task picks
// the wallet up on its next cycle.
func (c *tronChain) scheduleBackfill(address string) {
	if c.source == nil {
		return
	}
	task := c.deps.TaskFactory.CreateWalletBackfillTask(c.source, c.engine, address, 10*time.Minute)
	if err := tasks.Schedule(c.deps.Scheduler, task); err != nil {
		applog.L().Warn("failed to schedule tron wallet backfill", "address", address, "err", err)
	}
}

func (c *tronChain) network() models.TronNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.TronMainnet
	}
	return models.TronTestnetNile
}

// nodeAddress returns the configured gRPC endpoint, or the public TronGrid
// endpoint for the active network when unset — mainnet on mainnet, Nile
// testnet otherwise.
func (c *tronChain) nodeAddress() string {
	if c.cfg.NodeAddress != "" {
		return c.cfg.NodeAddress
	}
	if c.network() == models.TronMainnet {
		return "grpc.trongrid.io:50051"
	}
	return "grpc.nile.trongrid.io:50051"
}

// tronscanBaseURL returns the configured Tronscan API base, or the public host
// for the active network when unset. Mainnet and Nile are served by different
// Tronscan deployments, so a single static default would be wrong in one mode.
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
	// Canonical mode owns ingestion end to end. The legacy block parser and the
	// Tronscan wallet sync are deliberately not scheduled alongside it: both
	// write deposits for the same network on a different model, and running
	// either concurrently would double-count.
	if c.bundle != nil {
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
	out := []tasks.Task{
		c.deps.TaskFactory.CreateTronBlocksTask(constants.GetTronBlockchainID(c.network()), 1*time.Hour, 30*time.Second, c.manager, c.deps.Repos),
	}
	if c.source != nil {
		out = append(out, c.deps.TaskFactory.CreateWalletSyncTask(c.source, c.engine, 5*time.Minute, time.Minute))
	}
	return out
}

// signerBinding describes the custody identity this deployment signs Tron with.
//
// The address and the path are read from the SAME manager the outbound lane
// signs through, never reconstructed from a coin type — chain_signer_bindings is
// immutable, so a path recorded there that does not produce the recorded address
// is a permanent misstatement of where the treasury is.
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

// historyDiscovery builds the Tronscan source the bounded history lane walks.
//
// It is built from the same credentials as the legacy wallet-sync client but is
// deliberately its OWN instance: the two lanes have different rate budgets, and
// a bounded backfill sharing a limiter with a polling sync would let either
// starve the other.
//
// Returns nil without an API base URL. That is not silent — Provision refuses a
// Tron sweep lane when history cannot advance, so the consequence is reported
// where it matters rather than discovered as an idle consolidation lane.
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

// PublicAssetCapabilities reports what THIS process composed for Tron, which is
// the only thing the public API may admit money for.
//
// It reads composed values, never configuration. On mainnet
// TRON_OUTBOUND_ENABLED=true refuses the worker outright (A0 containment), so a
// capability that restated the switch would advertise a withdrawal lane that
// does not exist and queue payouts nothing can claim. Mainnet Tron therefore
// advertises deposit-only, truthfully.
//
// The bundle field is the deposit signal because Provision assigns it only
// after the canonical runtime has provisioned — the same field Tasks() reads,
// so what is advertised and what is scheduled cannot disagree.
//
// Both standards appear because both sides can serve them: the canonical
// decoder binds native and TRC-20, and tronoutbound's claim query admits
// exactly those two.
func (c *tronChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil {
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
			DepositEnabled:    true,
			WithdrawalEnabled: c.withdrawalWorker != nil,
			SweepEnabled:      c.sweepWorker != nil,
			SweepAssetKeys:    c.sweepAssetKeys,
		})
	}
	return capabilities
}

var (
	_ ActivationHookProvider        = (*tronChain)(nil)
	_ PublicAssetCapabilityProvider = (*tronChain)(nil)
)

// tronSolidifiedConfirmations is Tron's own solidification depth: the SR set
// signs a block solid after 19 confirmations, and below that a block can still
// be forked away by consensus rather than by an incident.
//
// It is the floor an operator may approve, not a default. 19 is also the number
// the pinned back-office regression renders (5 / 19, 14 remaining) — that value
// is read from chain_transactions and is untouched by this gate, which refuses
// at COMPOSITION time and writes nothing.
const tronSolidifiedConfirmations = 19

// requireApprovedTronConfirmations refuses a mainnet Tron runtime whose
// confirmation depth nobody approved.
//
// TRON_CANONICAL_CONFIRMATIONS carries `default=25`, and provisioning seeds that
// number into an IMMUTABLE confirmation-policy revision on first run. A default
// is exactly the wrong shape for that: the one number deciding when Tron money
// is treated as final would be chosen by whoever wrote the struct tag, on a
// deployment that never mentioned Tron confirmations at all, and could not be
// corrected in place afterwards.
//
// The approval is a RESTATEMENT of the value rather than a boolean for the same
// reason. An operator who sets TRON_CANONICAL_CONFIRMATIONS_APPROVED=true and
// then someone else raises or lowers the depth has approved a number they never
// saw; requiring the two to agree makes the approval false the moment the policy
// moves. Testnet is unaffected — a wrong depth there costs a re-provision, not
// money.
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

// tronTransportGate refuses the two gRPC transports that leak.
//
// # The credential, in every mode
//
// NewTronClient attaches TRON-PRO-API-KEY to every unary call as gRPC metadata.
// On an insecure channel that is HTTP/2 cleartext: the key is readable by
// anything on the path, and a stolen provider key is billable, rate-limitable
// and attributable to this deployment. There is no mode in which that is
// acceptable, and there is no deployment that needs it — a self-hosted node on a
// private link does not issue TronGrid keys. So the answer is a refusal rather
// than dropping the header silently, which would look like a working deployment
// until the provider started returning anonymous rate limits.
//
// # The channel, on public mainnet
//
// The default mainnet endpoint is grpc.trongrid.io:50051, plaintext, with
// TRON_NODE_TLS defaulting to false. Every signed sweep and withdrawal this
// process broadcasts would cross the public internet in the clear, where a path
// observer sees the transaction before the network does and an active one can
// drop or delay it. TLS is therefore required for a mainnet endpoint that is not
// on this host or a private network — the same public/private split
// httpclient.NewRestrictedTransport draws, decided here on the configured host
// because this runs once at startup rather than per dial.
//
// The classification is deliberately literal: a hostname is treated as PUBLIC
// unless it is loopback by name or a private/loopback IP literal. Resolving it
// would make startup depend on DNS and would let a rebind answer the question
// twice; guessing wrong in the safe direction only ever asks for TLS.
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
// become claimable.
//
// The sweep claim query selects only deposit wallets at
// history_sync_status = 'completed', and only the history backfill advances
// that column. No composed history lane means every wallet stays 'pending'
// forever and the lane runs a full, healthy-looking schedule that consolidates
// nothing — the exact silence this project keeps re-learning to refuse at
// startup instead.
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
