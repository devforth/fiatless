package chains

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/google/uuid"

	xrpl_rpc "github.com/Peersyst/xrpl-go/xrpl/rpc"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/provisioning"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	xrplruntimeassets "fiatless/internal/chainsync/xrpl/runtimeassets"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/evmsweep"
	"fiatless/internal/historybackfill"
	historyxrpl "fiatless/internal/historybackfill/xrpl"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	xrpl_routes "fiatless/internal/routes/xrpl"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"
	"fiatless/internal/wallets/xrpl"
	"fiatless/internal/xrploutbound"
	xrpl_client "fiatless/pkg/blockchains/xrpl/client"
	xrplwallet "fiatless/pkg/blockchains/xrpl/wallet"
	"fiatless/pkg/httpclient"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type xrplConfig struct {
	// Mode is injected from config.Config; it has no env tag.
	Mode       config.Mode
	Mnemonic   string  `env:"XRPL_WALLET_MNEMONIC"`
	Passphrase string  `env:"XRPL_WALLET_PASSPHRASE"`
	NodeUrl    string  `env:"XRPL_NODE_URL"`
	RPS        float64 `env:"XRPL_RPS, default=10"`

	// Canonical is the only thing that ingests XRPL; switching it off is refused.
	Canonical xrplruntime.Config

	// Sweep is the XRPL consolidation lane (internal/evmsweep).
	Sweep evmsweep.XRPLSweepTaskConfig
	// SweepPoliciesJSON admits only "native": an issued currency is amount_model
	// 'xrpl_decimal' with NULL decimals, which no sweep selector admits, so a
	// policy naming one is refused at startup.
	SweepPoliciesJSON string `env:"XRPL_SWEEP_POLICIES_JSON"`

	// Outbound is composed only alongside the canonical runtime: the spend gate
	// proves coverage from canonically observed effects, so without that runtime
	// nothing is ever admitted.
	Outbound xrploutbound.TaskConfig

	// HistoryMaximumAttempts is the retry budget of one wallet's history job;
	// past it the wallet is marked failed and never becomes sweepable.
	HistoryMaximumAttempts int `env:"XRPL_HISTORY_MAXIMUM_ATTEMPTS, default=10"`
	// HistoryFloorLedger is the oldest ledger this deployment claims its node can
	// serve. account_tx answers with the range it actually searched, and the
	// adapter refuses to call a wallet synchronized when that range starts above
	// this floor. Zero takes the network default.
	HistoryFloorLedger int64 `env:"XRPL_HISTORY_FLOOR_LEDGER"`
	History            historybackfill.Config
}

type xrplChain struct {
	cfg     xrplConfig
	manager *xrpl.WalletManager
	deps    Deps

	// bundle is the composed canonical runtime, non-nil only after a successful
	// Provision.
	bundle *xrplruntime.Bundle
	// withdrawalWorker is the outbound lane, non-nil only when it is switched on.
	withdrawalWorker *xrploutbound.Worker
	// sweepWorker is the consolidation lane, non-nil only when it is switched on.
	sweepWorker *evmsweep.XRPLSweepWorker

	// sweepAssetKeys are the asset keys the composed policy names; the published
	// sweep capability is ANDed with membership.
	sweepAssetKeys []string

	// The bounded history lane, assigned together in Provision after the
	// canonical runtime provisions: a history job's boundary is that checkpoint.
	historyWorker      *historybackfill.Worker
	historyHook        *historybackfill.ActivationEnqueuer
	historyNetworkID   uuid.UUID
	historyTaskTimeout time.Duration

	// assetRevision is the allowlist revision every decoder this process
	// composed is pinned to; see pinAssetRevision.
	assetRevision int64
}

// Provision composes and provisions the canonical XRPL runtime. It runs after
// Init and before any worker starts, and is idempotent.
func (c *xrplChain) Provision(ctx context.Context) error {
	if !c.cfg.Canonical.Enabled {
		return requireCanonical(
			"XRPL", c.cfg.Canonical.Enabled, "XRPL_CANONICAL_ENABLED")
	}
	if c.cfg.NodeUrl == "" {
		return fmt.Errorf("canonical XRPL runtime requires XRPL_NODE_URL")
	}
	config := c.cfg.Canonical
	if config.Owner == "" {
		config.Owner = "fiatless-xrpl"
	}
	// The Source speaks rippled's JSON-RPC directly and refuses a nil client:
	// an unlimited scanner against a shared public node gets the deployment banned.
	signer, err := c.signerBinding()
	if err != nil {
		return err
	}
	// Read before the first loader composes; every lane selects its assets
	// between this read and the one at the end of Provision.
	revisionBefore, err := newestActivatedAllowlistRevision(
		ctx, c.deps.DB, constants.GetXRPLBlockchainID(c.network()))
	if err != nil {
		return err
	}
	bundle, err := xrplruntime.New(c.deps.DB, chainxrpl.SourceConfig{
		URL: c.cfg.NodeUrl,
		Client: &http.Client{
			Timeout:   xrplNodeTimeout,
			Transport: httpclient.NewRateLimitedTransport(c.cfg.RPS, nil),
		},
	}, xrplruntime.Network{
		BlockchainID: constants.GetXRPLBlockchainID(c.network()),
		Reference:    c.canonicalReference(),
		Signer:       signer,
		// The sweep lane's claim queries require chain_asset_states.sweep_enabled,
		// which defaults to false and has no other writer; a lane switched on
		// without this would run its schedule and consolidate nothing.
		SweepEnabled: c.cfg.Sweep.Enabled,
	}, config)
	if err != nil {
		return fmt.Errorf("compose canonical XRPL runtime: %w", err)
	}
	if bundle == nil {
		return nil
	}
	if err := bundle.Provision(ctx); err != nil {
		return fmt.Errorf("provision canonical XRPL runtime: %w", err)
	}
	c.bundle = bundle

	if err := c.composeHistory(ctx, bundle.NetworkID()); err != nil {
		return err
	}
	worker, err := c.buildWithdrawalWorker(bundle.NetworkID())
	if err != nil {
		return fmt.Errorf("compose XRPL withdrawal worker: %w", err)
	}
	c.withdrawalWorker = worker
	sweeper, err := c.buildSweepWorker(bundle.NetworkID())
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

// composeHistory builds the bounded wallet-history lane. It runs after the
// canonical runtime has provisioned: the decoder is loaded from the activated
// allowlist revision through the same loader the live scanner uses. There is
// no "off" path: without this lane every deposit wallet stays at
// history_sync_status = 'pending' forever and consolidation claims nothing.
func (c *xrplChain) composeHistory(ctx context.Context, networkID uuid.UUID) error {
	snapshot, err := xrplruntimeassets.Load(ctx, c.deps.DB, networkID)
	if err != nil {
		return fmt.Errorf("load canonical XRPL assets for history: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return fmt.Errorf("compose XRPL history decoder: %w", err)
	}
	// Its own transport, not the scanner's: a backfill sharing a rate limiter
	// with the live scanner lets either starve the other.
	discovery, err := historyxrpl.NewNodeDiscovery(c.cfg.NodeUrl, &http.Client{
		Timeout:   xrplNodeTimeout,
		Transport: httpclient.NewRateLimitedTransport(c.cfg.RPS, nil),
	})
	if err != nil {
		return fmt.Errorf("compose XRPL history discovery: %w", err)
	}
	source, err := chainxrpl.NewSource(chainxrpl.SourceConfig{
		URL: c.cfg.NodeUrl,
		Client: &http.Client{
			Timeout:   xrplNodeTimeout,
			Transport: httpclient.NewRateLimitedTransport(c.cfg.RPS, nil),
		},
	})
	if err != nil {
		return fmt.Errorf("compose XRPL history ledger source: %w", err)
	}
	adapter, err := historyxrpl.NewAdapter(
		networkID, discovery, source, decoder,
		historyxrpl.Config{FloorLedger: c.historyFloorLedger()})
	if err != nil {
		return fmt.Errorf("compose XRPL history adapter: %w", err)
	}
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		return fmt.Errorf("compose XRPL history registry: %w", err)
	}
	// AddressExact must match the runtime writer's mode: classic addresses are
	// case-sensitive base58check, and two writers disagreeing credit different wallets.
	writer, err := canonical.NewWriter(
		c.deps.DB, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		return fmt.Errorf("compose XRPL history canonical writer: %w", err)
	}
	pageWriter, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		return fmt.Errorf("compose XRPL history page writer: %w", err)
	}
	store, err := historybackfill.NewSQLStore(c.deps.DB, pageWriter)
	if err != nil {
		return fmt.Errorf("compose XRPL history store: %w", err)
	}
	worker, err := historybackfill.NewWorker(store, registry, c.cfg.History)
	if err != nil {
		return fmt.Errorf("compose XRPL history worker: %w", err)
	}
	hook, err := historybackfill.NewActivationEnqueuer(historyxrpl.ActivationPlan(
		networkID, historyCheckpointMaximumAge, c.cfg.HistoryMaximumAttempts))
	if err != nil {
		return fmt.Errorf("compose XRPL history activation plan: %w", err)
	}
	// The task deadline is the attempt timeout plus the budget for recording its outcome.
	taskTimeout, err := c.cfg.History.ResolveTaskTimeout(0)
	if err != nil {
		return fmt.Errorf("compose XRPL history task timeout: %w", err)
	}
	c.historyWorker, c.historyHook, c.historyNetworkID = worker, hook, networkID
	c.historyTaskTimeout = taskTimeout
	return nil
}

// ActivationHook freezes H and enqueues an H-bounded history job inside the
// wallet-allocation transaction, satisfying chains.ActivationHookProvider.
func (c *xrplChain) ActivationHook() walletallocation.ActivationHook {
	if c.bundle == nil || c.historyHook == nil {
		return nil
	}
	return c.historyHook
}

// historyTask is the bounded import loop; nil when no history lane exists. It
// also enrolls pre-cutover wallets: without that, only wallets allocated after
// this runtime was switched on ever reach 'completed'. Gated on the composed
// lane so a test can drive this closure without inventing a bundle.
func (c *xrplChain) historyTask() *tasks.Task {
	if c.historyWorker == nil || c.historyHook == nil || c.historyNetworkID == uuid.Nil {
		return nil
	}
	cycle := c.historyWorker.Config().PollPeriod
	networks := []uuid.UUID{c.historyNetworkID}
	return &tasks.Task{
		Name:       "canonical-xrpl-history-" + c.historyNetworkID.String(),
		Timeout:    c.historyTaskTimeout,
		CycleDelay: &cycle,
		Do: func(ctx context.Context) error {
			return historybackfill.DrainWithEnrollment(
				ctx, c.deps.DB, c.historyHook, c.historyWorker,
				networks, c.enrollmentLimit())
		},
	}
}

// historyFloorLedger is the oldest ledger the node must prove it searched
// before a wallet may be called synchronized. Mainnet ledgers 1-32569 were
// lost in 2012, so 32570 is the oldest any server holds; other networks reset
// and start again at 1. XRPL_HISTORY_FLOOR_LEDGER overrides either.
func (c *xrplChain) historyFloorLedger() int64 {
	if c.cfg.HistoryFloorLedger > 0 {
		return c.cfg.HistoryFloorLedger
	}
	if c.cfg.Mode == config.ModeMainnet {
		return historyxrpl.MainnetFloorLedger
	}
	return historyxrpl.DefaultFloorLedger
}

func (c *xrplChain) enrollmentLimit() int { return existingWalletEnrollmentLimit }

// buildWithdrawalWorker binds the treasury account and rippled's submit call to
// the durable outbound state machine; (nil, nil) when switched off. Mainnet is
// refused while the A0 defects in docs/V1-DEFINITION-OF-DONE.md stand: an
// ambiguous submit is re-signed like a rejection while the original can still
// validate inside its LastLedgerSequence window, a double-pay path.
func (c *xrplChain) buildWithdrawalWorker(networkID uuid.UUID) (*xrploutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled {
		return nil, nil
	}
	if c.cfg.Mode == config.ModeMainnet {
		return nil, errors.New(
			"XRPL_OUTBOUND_ENABLED=true is refused on mainnet: an ambiguous submit is " +
				"re-signed like a rejection while the original can still validate (double-pay) " +
				"and no consolidation lane funds the treasury; mainnet XRPL runs deposit-only " +
				"until the A0/A4 items in docs/V1-DEFINITION-OF-DONE.md land")
	}
	if c.manager == nil {
		return nil, errors.New("XRPL withdrawals require an initialized wallet manager")
	}
	if err := tasks.ValidatePollInterval(
		"XRPL_OUTBOUND_POLL_INTERVAL", c.cfg.Outbound.PollInterval); err != nil {
		return nil, err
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
	// The signer derived its address from the key, the manager from the path; a
	// mismatch means every transaction is rejected tefBAD_AUTH after being
	// recorded as sent.
	if address := mainWallet.GetAddress().String(); signer.Address() != address {
		return nil, fmt.Errorf(
			"XRPL treasury signer holds %s but the wallet manager derived %s",
			signer.Address(), address)
	}
	// Its own client, not the scanner's: a submit queued behind ledger reads is
	// a withdrawal whose LastLedgerSequence expires in the queue.
	node, err := xrploutbound.NewNodeRPC(c.cfg.NodeUrl, &http.Client{
		Timeout:   xrplNodeTimeout,
		Transport: httpclient.NewRateLimitedTransport(c.cfg.RPS, nil),
	})
	if err != nil {
		return nil, err
	}
	return xrploutbound.NewWorker(store, node, signer, c.cfg.Outbound.WorkerConfig(networkID))
}

// buildSweepWorker composes the XRPL consolidation lane; (nil, nil) when
// XRPL_SWEEP_ENABLED is unset. Mainnet is refused for the lane's own reason:
// a consolidation that never lands cannot release its fee hold, because the
// no-send proof in protect_evm_sweep_leg_execution reads only the Tron sidecar,
// so the hold stays active and understates the project's balance permanently.
// Composed after composeHistory: nextReservableSweepItem requires
// history_sync_status = 'completed', which only the history lane writes.
func (c *xrplChain) buildSweepWorker(
	networkID uuid.UUID,
) (*evmsweep.XRPLSweepWorker, error) {
	reference := c.canonicalReference()
	policies, enabled, err := resolveXRPLSweepPolicies(
		c.cfg.Sweep, c.cfg.SweepPoliciesJSON, reference,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve XRPL consolidation configuration: %w", err)
	}
	if !enabled {
		return nil, nil
	}
	if c.cfg.Mode == config.ModeMainnet {
		return nil, errors.New(
			"XRPL_SWEEP_ENABLED=true is refused on mainnet: a consolidation that " +
				"never lands cannot release its fee hold, because " +
				"protect_evm_sweep_leg_execution's no-send proof still reads only the " +
				"Tron sidecar, so the hold stays active and permanently understates " +
				"the project's available balance; mainnet XRPL consolidates once the " +
				"expired-unsent item in G6 of docs/V1-DEFINITION-OF-DONE.md lands")
	}
	if c.cfg.NodeUrl == "" {
		return nil, errors.New("XRPL consolidation requires XRPL_NODE_URL")
	}
	// Refused rather than dereferenced: a chain whose Init never ran has no
	// deps, and every check below reads the database.
	if c.deps.DB == nil {
		return nil, errors.New(
			"XRPL consolidation requires an initialized chain: set XRPL_WALLET_MNEMONIC")
	}
	// Provisioning sets sweep_enabled from XRPL_SWEEP_ENABLED, so this normally
	// passes; it catches an asset quarantined afterwards, which would otherwise
	// silence the lane rather than stop it.
	if err := assertSweepableAssets(
		c.deps.DB, networkID, "XRPL", "XRPL_SWEEP_ENABLED"); err != nil {
		return nil, err
	}
	// The converse: every asset carrying the capability must be one this process
	// can plan, or an operator's `enable-asset -sweep` on a token the policy does
	// not name is a permanent, silent skip advertised as consolidation.
	if err := refuseUnpolicedSweepAssets(
		c.deps.DB, networkID, "XRPL", "XRPL_SWEEP_POLICIES_JSON",
		policies.AssetKeys(evmsweep.XRPLProfile.Namespace, reference),
	); err != nil {
		return nil, err
	}
	// The same set the guard checked is what may be advertised.
	c.sweepAssetKeys = policies.AssetKeys(evmsweep.XRPLProfile.Namespace, reference)
	// Checked on the composed lane, not a flag: a nil worker here means no
	// deposit account ever leaves history_sync_status = 'pending'.
	if c.historyWorker == nil || c.historyHook == nil {
		return nil, errors.New(
			"XRPL consolidation requires the wallet-history lane: every deposit " +
				"account stays at history_sync_status = 'pending' without it, and the " +
				"sweep claim query requires 'completed', so the lane would claim " +
				"nothing and report success")
	}

	sweepConfig := c.cfg.Sweep
	// Its own transports, not the scanner's: a balance read queued behind
	// ledger reads is a plan quoted against a stale observation.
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
	// The fee policy digest is derived from the offered fee inside
	// NewXRPLPlanningNetwork; a configured one would go stale against the fee.
	planning, err := evmsweep.NewXRPLPlanningNetwork(
		networkID, reference, xrplSweepProviderID, node, sweepConfig.FeeDrops,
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
	// The broadcaster is a separate argument: XRPLSweepNode cannot submit by
	// construction, so an observation or fee-quote path cannot move money.
	return evmsweep.NewXRPLSweepWorker(
		store, executions, observation, planning, accountNode,
		sweepConfig.WorkerConfig(),
	)
}

// Tasks returns the canonical runtime's loops. XRPL has no legacy ingestion, so
// an unprovisioned runtime simply contributes nothing.
func (c *xrplChain) Tasks() []tasks.Task {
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
	if history := c.historyTask(); history != nil {
		out = append(out, *history)
	}
	return out
}

// canonicalReference is the CAIP-2 reference, the network id itself. The
// runtime verifies it against server_info before provisioning and refuses a
// rippled too old to name its network rather than reading silence as Mainnet.
func (c *xrplChain) canonicalReference() string {
	if c.network() == models.XRPLMainnet {
		return xrplruntime.MainnetReference
	}
	return xrplruntime.TestnetReference
}

// xrplNodeTimeout is a backstop against a socket that never answers, not the
// request deadline: the caller's context is.
const xrplNodeTimeout = 30 * time.Second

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
	c.deps = d

	client := xrpl_client.NewXRPLClient(&xrpl_rpc.Config{URL: c.cfg.NodeUrl}, c.cfg.RPS)

	c.manager = xrpl.NewWalletManager(wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase), client, d.Repos, c.network())
	if err := c.manager.Init(); err != nil {
		return false, fmt.Errorf("initialize xrpl wallet manager: %w", err)
	}
	return true, nil
}

func (c *xrplChain) RegisterRoutes(router *routes.Router) {
	xrpl_routes.NewHandler(c.manager, c.deps.Repos, c.network()).Register(router)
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

// ValidateTasks proves canonical mode owns XRPL's schedule exactly; a lane
// short one loop starts cleanly and then does not do that part of its job.
func (c *xrplChain) ValidateTasks(provided []tasks.Task) error {
	if !c.cfg.Canonical.Enabled {
		return nil
	}
	if c.bundle == nil {
		return errors.New("canonical XRPL runtime is not provisioned")
	}
	expected := canonicalScannerTasks("xrpl", c.bundle.NetworkID().String())
	if history := c.historyTask(); history != nil {
		expected = append(expected, history.Name)
	}
	if c.withdrawalWorker != nil {
		expected = append(expected, c.withdrawalWorker.TaskNames(c.cfg.Outbound)...)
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

// PublicAssetCapabilities reports what this process composed, never
// configuration: mainnet refuses the outbound worker outright. Both standards
// are advertised for withdrawal: the decoder reads RippleState deltas and
// xrploutbound's claim query admits 'xrpl_issued', and admission ANDs this
// capability with the database flag. No issued deposit: an account cannot
// receive an IOU without a trust line, and nothing here creates one for a
// deposit wallet (G6 in docs/V1-DEFINITION-OF-DONE.md). An issued currency is
// still admitted inert and enabled by a separate audited act.
func (c *xrplChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	// A startup that refused to pin a revision composed a split process; it
	// advertises nothing, whatever its scanner has since adopted.
	if c.bundle == nil || c.assetRevision == 0 {
		return nil
	}
	networkID := constants.GetXRPLBlockchainID(c.network())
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
			// The composed worker, not XRPL_SWEEP_ENABLED: mainnet refuses the
			// worker outright.
			SweepEnabled:   c.sweepWorker != nil,
			SweepAssetKeys: c.sweepAssetKeys,
		},
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardXRPLIssued,
			AllowlistRevision: c.assetRevision,
			LiveRevision:      c.bundle.Revision,
			// No trust line, no deposit.
			DepositEnabled: false,
			// The same decoder and worker, so an IOU is paid out as XRP is;
			// xrploutbound refuses the payment unless the destination's trust
			// line has been observed.
			WithdrawalEnabled: c.withdrawalWorker != nil,
		},
	}
}

// SweepSessionOpeners hands the console the lane's own session tick; nil when
// XRPL_SWEEP_ENABLED is unset.
func (c *xrplChain) SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener {
	if c.sweepWorker == nil || c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]SweepSessionOpener{c.bundle.NetworkID(): c.sweepWorker}
}

// LiveRevisions hands the console the scanner's current allowlist revision,
// so an admission can report whether this process already decodes the asset.
// XRPL has no describer: an issued currency is an issuer plus a currency
// code, approved and admitted at the CLI, not a contract to ask.
func (c *xrplChain) LiveRevisions() map[uuid.UUID]func() int64 {
	if c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]func() int64{c.bundle.NetworkID(): c.bundle.Revision}
}

var (
	_ PublicAssetCapabilityProvider = (*xrplChain)(nil)
	_ ActivationHookProvider        = (*xrplChain)(nil)
	_ SweepSessionOpenerProvider    = (*xrplChain)(nil)
	_ LiveRevisionProvider          = (*xrplChain)(nil)
)

// signerBinding describes the custody identity this deployment signs XRPL with.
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
		Mainnet:            c.cfg.Mode == config.ModeMainnet,
		ChangeReason:       "initial XRPL custody binding",
	}, nil
}

// ── The XRPL consolidation lane's configuration and custody boundary ────────

const (
	// xrplSweepProviderID labels this lane's rows; distinct from the withdrawal
	// lane's "xrpl-jsonrpc" so an audit can tell which lane wrote one.
	xrplSweepProviderID = "xrpl-sweep-jsonrpc"

	// xrplSweepSignerKeyReferenceLabel names the one role this lane resolves: an
	// XRPL Payment is signed by the account the money leaves, so there is no
	// treasury label.
	xrplSweepSignerKeyReferenceLabel = "xrpl-sweep-source"
	// xrplSweepSignerKeyVersion names the derivation contract, not the key.
	xrplSweepSignerKeyVersion = "xrpl-address-v1"
)

// xrplSweepPolicyConfig is the per-asset entry of XRPL_SWEEP_POLICIES_JSON;
// only "native" is admissible (see SweepPoliciesJSON).
type xrplSweepPolicyConfig struct {
	AssetKey             string                   `json:"asset_key"`
	MinimumSweepAmount   string                   `json:"minimum_sweep_amount"`
	RetainAmount         string                   `json:"retain_amount"`
	ObservationMaxAge    evmSweepDurationOverride `json:"observation_max_age"`
	ReferenceMaxBlockGap *int64                   `json:"reference_max_block_gap"`
	ProviderQuoteMaxAge  evmSweepDurationOverride `json:"provider_quote_max_age"`
}

// resolveXRPLSweepPolicies validates the consolidation configuration and
// returns the policy set plus whether consolidation is on. RetainAmount is what
// to leave on top of the ledger's reserve; the reserve itself is read from the
// chain per account, because it moves with owner_count and amendments.
func resolveXRPLSweepPolicies(
	config evmsweep.XRPLSweepTaskConfig,
	policiesJSON string,
	reference string,
) (evmsweep.PolicySet, bool, error) {
	entries, err := parseXRPLSweepPolicies(policiesJSON)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if !config.Enabled {
		// A policy present with the switch off is a configuration mistake worth naming.
		if len(entries) != 0 {
			return evmsweep.PolicySet{}, false, errors.New(
				"XRPL sweep policies require XRPL_SWEEP_ENABLED=true",
			)
		}
		set, err := evmsweep.NewPolicySet(nil)
		return set, false, err
	}
	// Validated here as well as in NewXRPLPlanningNetwork so the failure names the setting.
	if config.FeeDrops <= 0 {
		return evmsweep.PolicySet{}, false, errors.New(
			"XRPL_SWEEP_FEE_DROPS must be positive: a zero fee would quote a " +
				"consolidation as costing nothing and offer the ledger less than the " +
				"reference cost, so it would never be included",
		)
	}
	if err := tasks.ValidatePollInterval("XRPL_SWEEP_POLL_INTERVAL", config.PollInterval); err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if len(entries) == 0 {
		return evmsweep.PolicySet{}, false, errors.New(
			"enabled XRPL sweep requires at least one asset policy",
		)
	}

	policies := make([]evmsweep.AssetPolicy, 0, len(entries))
	for _, entry := range entries {
		if err := entry.validateExplicitFreshness(); err != nil {
			return evmsweep.PolicySet{}, false, err
		}
		policy := evmsweep.AssetPolicy{
			// ChainID stays zero off EIP-155, as the schema's chain-identity pairing
			// requires; anything else makes the policy unmatchable and the lane idle.
			Namespace:            "xrpl",
			Reference:            reference,
			AssetKey:             entry.AssetKey,
			MinimumSweepAmount:   entry.MinimumSweepAmount,
			RetainAmount:         entry.RetainAmount,
			ObservationMaxAge:    evmsweep.DefaultObservationMaxAge,
			ReferenceMaxBlockGap: evmsweep.XRPLReferenceMaxBlockGap,
			ProviderQuoteMaxAge:  evmsweep.DefaultProviderQuoteMaxAge,
		}
		if entry.ObservationMaxAge.set {
			policy.ObservationMaxAge = entry.ObservationMaxAge.value
		}
		if entry.ReferenceMaxBlockGap != nil {
			policy.ReferenceMaxBlockGap = *entry.ReferenceMaxBlockGap
		}
		if entry.ProviderQuoteMaxAge.set {
			policy.ProviderQuoteMaxAge = entry.ProviderQuoteMaxAge.value
		}
		policies = append(policies, policy)
	}
	// NewPolicySet validates every policy, overrides included.
	set, err := evmsweep.NewPolicySet(policies)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	return set, true, nil
}

func (entry xrplSweepPolicyConfig) validateExplicitFreshness() error {
	if entry.ObservationMaxAge.set && entry.ObservationMaxAge.value == 0 {
		return errors.New("XRPL sweep observation maximum age override must not be zero")
	}
	if entry.ReferenceMaxBlockGap != nil && *entry.ReferenceMaxBlockGap == 0 {
		return errors.New("XRPL sweep reference maximum block gap override must not be zero")
	}
	if entry.ProviderQuoteMaxAge.set && entry.ProviderQuoteMaxAge.value == 0 {
		return errors.New("XRPL sweep provider quote maximum age override must not be zero")
	}
	return nil
}

// parseXRPLSweepPolicies decodes strictly: unknown fields, duplicate members
// and trailing data are refused, so a misspelled "retain_amount" is a startup
// failure rather than a zero that consolidates an address to its bare reserve.
func parseXRPLSweepPolicies(raw string) ([]xrplSweepPolicyConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	if err := rejectDuplicateEVMOutboundJSONMembers(raw); err != nil {
		return nil, errors.New(strings.ReplaceAll(err.Error(), "EVM_OUTBOUND", "XRPL_SWEEP"))
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var entries []xrplSweepPolicyConfig
	if err := decoder.Decode(&entries); err != nil {
		return nil, fmt.Errorf("decode XRPL_SWEEP_POLICIES_JSON: %w", err)
	}
	if entries == nil {
		return nil, errors.New("XRPL_SWEEP_POLICIES_JSON must be an array")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("XRPL_SWEEP_POLICIES_JSON has trailing data")
		}
		return nil, fmt.Errorf("decode trailing XRPL_SWEEP_POLICIES_JSON data: %w", err)
	}
	return entries, nil
}

// xrplBIP32KeyGenerator is the slice of the wallet package the resolver needs;
// an interface so a test can drive it without a mnemonic.
type xrplBIP32KeyGenerator interface {
	CreateBIP32Key(
		coinType uint32, account uint32, chain uint32, addressIndex uint32,
	) (*hdkeychain.ExtendedKey, error)
}

// registryXRPLSweepSourceSignerResolver derives the key for one XRPL
// consolidation identity and returns it wrapped, never raw. It serves one role:
// an XRPL Payment is signed by the account the money leaves, so a treasury
// identity reaching here is refused.
type registryXRPLSweepSourceSignerResolver struct {
	blockchainID uuid.UUID
	keyGenerator xrplBIP32KeyGenerator
}

func newXRPLSweepSourceSignerResolver(
	blockchainID uuid.UUID,
	keyGenerator xrplBIP32KeyGenerator,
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

// ResolveXRPLSourceSigner validates the identity, derives the key, then
// compares the derived address against the recorded one: a re-pointed wallet
// index would otherwise sign for the wrong address, and the SDK signs whatever
// Account it is handed, so the tefBAD_AUTH would come after the send was recorded.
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
	// The same construction the wallet manager uses; deriving the classic
	// address a second way is how two spellings of one account appear.
	signer, err := xrploutbound.NewKeySigner(xrplwallet.FromBip32Key(key))
	if err != nil {
		return evmsweep.ResolvedXRPLSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	// Compared exactly: base58check is case-significant.
	if signer.Address() != identity.SourceAddress {
		return evmsweep.ResolvedXRPLSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	// The reference records which key without revealing it and must be lowercase
	// throughout, so every component is a UUID or a number. No chain-id component:
	// XRPL has none, and a zero would read as "chain zero".
	reference := fmt.Sprintf(
		"local://%s/%s/%s/%s/%s/%s/%d/%d",
		xrplSweepSignerKeyReferenceLabel,
		identity.BlockchainID,
		identity.ProjectID,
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

// validIdentity re-checks every field the resolver is entitled to check. The
// role must be the deposit wallet: a treasury identity is a leg kind this lane
// does not have, and serving it would hand out the treasury's key. The EIP-155
// chain id must be zero: an EVM signing path uses it as a replay fence.
func (resolver *registryXRPLSweepSourceSignerResolver) validIdentity(
	identity evmsweep.SourceSignerIdentity,
) bool {
	return resolver != nil &&
		!nilEVMSweepResolverDependency(resolver.keyGenerator) &&
		identity.Role == evmsweep.SignerRoleDepositWallet &&
		identity.ProjectID != uuid.Nil &&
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
