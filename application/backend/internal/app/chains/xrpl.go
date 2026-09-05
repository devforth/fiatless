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
	// Mode is injected from config.Config before any network-derived value is
	// read. It deliberately has no env tag: MODE has one process-wide owner.
	Mode       config.Mode
	Mnemonic   string  `env:"XRPL_WALLET_MNEMONIC"`
	Passphrase string  `env:"XRPL_WALLET_PASSPHRASE"`
	NodeUrl    string  `env:"XRPL_NODE_URL"`
	RPS        float64 `env:"XRPL_RPS, default=10"`

	// Canonical XRPL runtime (internal/chainsync/xrpl/runtime). Default OFF.
	// This chain has no legacy ingestion task, so the canonical lane is its only
	// writer when enabled.
	Canonical xrplruntime.Config

	// Sweep is the durable XRPL consolidation lane (internal/evmsweep, the
	// chain-neutral engine behind the EVM name). Default OFF.
	Sweep evmsweep.XRPLSweepTaskConfig
	// SweepPoliciesJSON is the per-asset consolidation policy, in the same JSON
	// shape the other chains use. Only "native" is admissible today: an XRPL
	// issued currency is amount_model 'xrpl_decimal' with NULL decimals, which no
	// sweep selector admits, so a policy naming one is refused at startup rather
	// than starting a lane that claims nothing.
	SweepPoliciesJSON string `env:"XRPL_SWEEP_POLICIES_JSON"`

	// Outbound is the durable withdrawal execution lane (internal/xrploutbound).
	// Default OFF, and only composed alongside the canonical runtime: the
	// database's spend gate proves a withdrawal is covered from canonically
	// observed effects, so a lane running without that runtime would find
	// nothing admitted and send nothing, silently.
	Outbound xrploutbound.TaskConfig

	// History bounds the wallet backfill lane. It lives here rather than in
	// xrplruntime.Config because the adapter is composed by this module; the
	// values mirror Tron's, whose lane has the same shape.
	CheckpointMaximumAge   time.Duration `env:"XRPL_CHECKPOINT_MAXIMUM_AGE, default=10m"`
	HistoryMaximumAttempts int           `env:"XRPL_HISTORY_MAXIMUM_ATTEMPTS, default=10"`
	HistoryTaskTimeout     time.Duration `env:"XRPL_HISTORY_TASK_TIMEOUT"`
	// ExistingWalletEnrollmentLimit bounds how many pre-cutover deposit wallets
	// one history cycle enrolls, so a large existing address book converges
	// gradually instead of freezing the lane behind one huge pass.
	ExistingWalletEnrollmentLimit int `env:"XRPL_EXISTING_WALLET_ENROLLMENT_LIMIT, default=100"`
	// HistoryFloorLedger is the oldest ledger this deployment claims its node can
	// serve. account_tx answers with the range it ACTUALLY searched, and the
	// adapter refuses to call a wallet synchronized when that range starts above
	// this floor — see historyxrpl.Config.FloorLedger for why a short page is not
	// proof of completeness. Zero takes the network default.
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

	// sweepAssetKeys are the asset keys the composed policy names on this network.
	// The published sweep capability is ANDed with membership of this set, so a
	// gate opened on an asset no policy covers is not advertised while it waits
	// for the restart that refuses it.
	sweepAssetKeys []string

	// The bounded history lane. All three are assigned together in Provision,
	// after the canonical runtime has provisioned: the boundary a history job
	// freezes IS that runtime's checkpoint, so there is nothing to enqueue
	// against before it exists.
	historyWorker      *historybackfill.Worker
	historyHook        *historybackfill.ActivationEnqueuer
	historyNetworkID   uuid.UUID
	historyTaskTimeout time.Duration

	// assetRevision is the immutable allowlist revision every decoder this
	// process composed for XRPL is pinned to. Published with the capability; see
	// pinAssetRevision.
	assetRevision int64
}

// Provision composes and provisions the canonical XRPL runtime when
// XRPL_CANONICAL_ENABLED is set. It runs after Init and before any worker
// starts, satisfying chains.Provisioner, and is idempotent.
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
	// The Source speaks rippled's JSON-RPC itself rather than going through the
	// SDK, so it needs this deployment's rate-limited transport handed to it.
	// It refuses a nil client rather than defaulting: an unlimited scanner
	// against a shared public node gets the deployment banned, silently.
	signer, err := c.signerBinding()
	if err != nil {
		return err
	}
	// Read before the first loader composes. The live runtime, the history
	// decoder, the withdrawal lane and the consolidation lane all select their
	// assets between this read and the one at the end of Provision.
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
		// which defaults to false and has no other writer. Provisioning is the only
		// place it is set, so a lane switched on without this would run its whole
		// schedule and consolidate nothing — the "column with no writer" shape this
		// project has already shipped twice.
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

// composeHistory builds the bounded wallet-history lane.
//
// It runs after the canonical runtime has provisioned, and it must: the adapter
// needs a decoder pinned to the activated allowlist revision, and on a fresh
// deployment that revision does not exist until provisioning seeds it. The
// decoder is loaded from that same revision through the same loader the live
// scanner uses, so history and live parse identically rather than by agreement.
//
// There is no "off" path. Every other chain's history lane can be composed away
// by leaving an explorer credential unset; this one talks only to the node the
// scanner already talks to, so an XRPL deployment that provisions canonically
// always has one. That matters because the absence is invisible: without this
// lane every deposit wallet stays at history_sync_status = 'pending' forever and
// any future consolidation lane silently claims nothing.
func (c *xrplChain) composeHistory(ctx context.Context, networkID uuid.UUID) error {
	snapshot, err := xrplruntimeassets.Load(ctx, c.deps.DB, networkID)
	if err != nil {
		return fmt.Errorf("load canonical XRPL assets for history: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return fmt.Errorf("compose XRPL history decoder: %w", err)
	}
	// Its own transport, not the scanner's: a bounded backfill sharing a rate
	// limiter with a live scanner lets either starve the other, and the scanner
	// falling behind is what makes deposits late.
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
	// AddressExact must match the runtime writer's mode for this network. XRPL
	// classic addresses are case-sensitive base58check, so folding would let two
	// distinct addresses collide onto one balance — and the two writers
	// disagreeing about it would make history and live credit different wallets.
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
		networkID, c.cfg.CheckpointMaximumAge, c.cfg.HistoryMaximumAttempts))
	if err != nil {
		return fmt.Errorf("compose XRPL history activation plan: %w", err)
	}
	// One rule for all five families: a task deadline that cannot outlast an
	// attempt plus the budget for recording its outcome is refused here, at
	// Provision, rather than clamped every cycle at runtime.
	taskTimeout, err := c.cfg.History.ResolveTaskTimeout(c.cfg.HistoryTaskTimeout)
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

// historyTask is the bounded import loop. Nil when no history lane exists, so a
// deployment without one schedules nothing rather than polling an empty queue.
//
// It enrolls pre-cutover wallets as well as draining pages. Without that half,
// only wallets allocated after this runtime was switched on ever reach
// history_sync_status = 'completed', and every address that already existed is
// silently excluded from consolidation for the life of the deployment.
//
// The gate is the composed lane rather than the bundle: composeHistory runs only
// after the bundle provisions, so the two are equivalent in production, and
// naming the lane lets a test drive this exact closure without inventing a
// bundle — which would prove nothing about whether the lane is reachable.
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

// historyFloorLedger is the oldest ledger this deployment's node must prove it
// searched before a wallet may be called synchronized.
//
// Mainnet's floor is a fact of the network rather than a preference: ledgers
// 1-32569 were lost in 2012, so 32570 is the oldest ledger any server can hold
// and an archive node reports exactly it. Other networks are reset periodically
// and start again at 1; an operator running against a node that was provisioned
// after a reset raises XRPL_HISTORY_FLOOR_LEDGER to that node's earliest
// available ledger, which is a deliberate, recorded statement about how far back
// this deployment's history actually reaches.
func (c *xrplChain) historyFloorLedger() int64 {
	if c.cfg.HistoryFloorLedger > 0 {
		return c.cfg.HistoryFloorLedger
	}
	if c.cfg.Mode == config.ModeMainnet {
		return historyxrpl.MainnetFloorLedger
	}
	return historyxrpl.DefaultFloorLedger
}

// enrollmentLimit keeps the zero value usable: the env default only applies when
// the process loaded configuration, and a directly constructed chain must not
// silently enroll nothing.
func (c *xrplChain) enrollmentLimit() int {
	if c.cfg.ExistingWalletEnrollmentLimit > 0 {
		return c.cfg.ExistingWalletEnrollmentLimit
	}
	return 100
}

// buildWithdrawalWorker binds the treasury account and rippled's submit call to
// the durable outbound state machine. It returns (nil, nil) when XRPL
// withdrawals are switched off, which is the default.
//
// Mainnet is refused OUTRIGHT while the lane's A0 defects stand (see
// docs/V1-DEFINITION-OF-DONE.md): an ambiguous submit is requeued and
// re-signed exactly like a rejection while the first signed transaction can
// still validate inside its LastLedgerSequence window — a double-pay path —
// and migration 44's single-send rule enforces only window closure in SQL,
// not hash absence. No consolidation lane funds the treasury either.
// Deposit-only mainnet is allowed. The refusal is removed in the same commit
// that completes XRPL's A0/A4 work.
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
	// The signer derived its own address from the key; the manager derived one
	// from the path. They must be the same account, and a mismatch means the
	// lane would sign for an account the ledger does not consider the payer —
	// every transaction rejected as tefBAD_AUTH after being recorded as sent.
	if address := mainWallet.GetAddress().String(); signer.Address() != address {
		return nil, fmt.Errorf(
			"XRPL treasury signer holds %s but the wallet manager derived %s",
			signer.Address(), address)
	}
	// Its own client, not the scanner's: a submit queued behind a backlog of
	// ledger reads is a withdrawal whose LastLedgerSequence expires in the queue.
	node, err := xrploutbound.NewNodeRPC(c.cfg.NodeUrl, &http.Client{
		Timeout:   xrplNodeTimeout,
		Transport: httpclient.NewRateLimitedTransport(c.cfg.RPS, nil),
	})
	if err != nil {
		return nil, err
	}
	owner := c.cfg.Outbound.Owner
	if owner == "" {
		owner = "fiatless-xrpl-outbound"
	}
	return xrploutbound.NewWorker(store, node, signer, xrploutbound.WorkerConfig{
		Owner: owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: c.cfg.Outbound.LeaseDuration,
		LedgerWindow:  c.cfg.Outbound.LedgerWindow,
		FeeDrops:      c.cfg.Outbound.FeeDrops,
		RetryDelay:    c.cfg.Outbound.RetryDelay,
		ProviderID:    "xrpl-jsonrpc",
	})
}

// buildSweepWorker composes the durable XRPL consolidation lane. It returns
// (nil, nil) when XRPL_SWEEP_ENABLED is unset, which is the default.
//
// # Mainnet is refused, and for a reason of its own
//
// Not the withdrawal lane's reason. This lane cannot double-pay: an XRPL
// consolidation carries a per-account SEQUENCE, so two signings at one sequence
// are mutually exclusive on chain, and a consolidation moves the deposit
// account's balance to the treasury — a second one after an ambiguous submit
// moves nothing the first did not.
//
// What it cannot yet do is RELEASE a fee hold for a consolidation that never
// lands. protect_evm_sweep_leg_execution's no-send proof reads
// tron_sweep_transaction_intents by name, so an XRPL leg cannot reach
// `expired_unsent` at all — its hold stays active, which understates the
// project's available balance and shrinks what it may withdraw, permanently and
// silently. Migration 103 records last_ledger_sequence as an integer precisely
// so that exit becomes a trigger change rather than a data migration; until it
// lands, mainnet XRPL consolidates nothing. See docs/V1-DEFINITION-OF-DONE.md,
// U7.
//
// It is composed AFTER composeHistory deliberately. nextReservableSweepItem
// requires deposit.history_sync_status = 'completed', and the XRPL history lane
// is the only writer of that value — a consolidation lane composed without it
// would claim nothing, forever, while reporting success on every tick.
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
	// Refused rather than dereferenced. Every check below reads the database, and
	// a chain whose Init never ran — no mnemonic, so no wallet manager and no
	// deps — would panic inside assertSweepableAssets instead of saying which
	// dependency is missing.
	if c.deps.DB == nil {
		return nil, errors.New(
			"XRPL consolidation requires an initialized chain: set XRPL_WALLET_MNEMONIC")
	}
	// The lane's own claim query requires an active asset with sweep_enabled.
	// Provisioning sets that from XRPL_SWEEP_ENABLED, so this normally passes —
	// it catches the asset being quarantined afterwards, which would otherwise
	// turn the lane silent rather than stopping it.
	if err := assertSweepableAssets(
		c.deps.DB, networkID, "XRPL", "XRPL_SWEEP_ENABLED"); err != nil {
		return nil, err
	}
	// And the converse: every asset that CARRIES the capability must be one this
	// process can plan. Without this an operator's `enable-asset -sweep` on a token
	// XRPL_SWEEP_POLICIES_JSON does not name is permanent and silent — the planner
	// resolves no policy for it and skips it, while the merchant API advertises
	// consolidation for it. Ran on EVM only until this landed.
	if err := refuseUnpolicedSweepAssets(
		c.deps.DB, networkID, "XRPL", "XRPL_SWEEP_POLICIES_JSON",
		policies.AssetKeys(evmsweep.XRPLProfile.Namespace, reference),
	); err != nil {
		return nil, err
	}
	// Kept for PublicAssetCapabilities: the same set the guard just checked the
	// database against is what may be advertised.
	c.sweepAssetKeys = policies.AssetKeys(evmsweep.XRPLProfile.Namespace, reference)
	// The history lane is the second precondition, and it is checked on the
	// composed lane rather than on a config flag: composeHistory has already run
	// by the time this is called, and a nil worker here means no deposit account
	// will ever leave history_sync_status = 'pending'.
	if c.historyWorker == nil || c.historyHook == nil {
		return nil, errors.New(
			"XRPL consolidation requires the wallet-history lane: every deposit " +
				"account stays at history_sync_status = 'pending' without it, and the " +
				"sweep claim query requires 'completed', so the lane would claim " +
				"nothing and report success")
	}

	sweepConfig := c.cfg.Sweep
	if sweepConfig.Owner == "" {
		sweepConfig.Owner = "fiatless-xrpl-sweep"
	}
	// Its own transports, not the scanner's: a balance read queued behind a
	// backlog of ledger reads is a plan quoted against a stale observation, and
	// this lane's freshness window is minutes.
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
	// The fee policy digest is DERIVED from the offered fee inside
	// NewXRPLPlanningNetwork, never configured beside it. A configured digest
	// would stay constant while the fee it claims to describe changed, and plans
	// quoted under both would claim to share a policy.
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
	// The broadcaster is a SEPARATE argument from the node above, and
	// deliberately so: XRPLSweepNode cannot submit by construction, which is what
	// stops an observation or fee-quote path from moving money by mistake. Both
	// happen to be backed by the same JSON-RPC client here; the split is at the
	// call site, where it can be checked.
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

// canonicalReference is the CAIP-2 reference for this network, which on XRPL is
// the network id itself. The runtime verifies it against the node's server_info
// before provisioning, and refuses a rippled too old to name its own network
// rather than reading the silence as Mainnet.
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
			// V1 uses one derived XRPL account per deposit wallet. It does not
			// invent a destination tag for this mode.
			return wallet.GetAddress().String(), nil
		},
	)
	if err != nil {
		return nil, err
	}
	return []*walletallocation.ManagerAllocator{allocator}, nil
}

// ValidateTasks proves that canonical mode owns XRPL's schedule exactly.
//
// XRPL has no legacy ingestion task, so unlike Bitcoin and Solana there is
// nothing today that could double-count. The check still earns its place on the
// other half: a canonical lane short one loop starts cleanly and then simply
// does not do that part of its job, which is the failure mode this codebase has
// hit repeatedly.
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

// PublicAssetCapabilities reports what THIS process composed for XRPL, which is
// the only thing the public API may admit money for.
//
// It reads composed values, never configuration. On mainnet
// XRPL_OUTBOUND_ENABLED=true refuses the worker outright (A0 containment), so
// mainnet XRPL advertises deposit-only truthfully.
//
// Both standards are advertised for WITHDRAWAL. The decoder reads RippleState
// deltas and xrploutbound's claim query admits asset.standard = 'xrpl_issued',
// so an issued currency is visible to both halves — and leaving it out here
// would make the whole lane unreachable however the operator configured it,
// because admission ANDs this capability with the database flag and
// CreateQueuedWithdrawal is the only writer of withdrawals rows.
//
// # Why an issued DEPOSIT is not advertised
//
// An XRPL account cannot receive an IOU until it holds a trust line to that
// (currency, issuer), and nothing in this process creates one for a deposit
// wallet: allocation derives an address and stops. Advertising the deposit
// promises an address that is guaranteed to reject the payment — the money
// never moves, so it is not lost, but the merchant is told a working address
// exists when none does. The trust line is G6's work in
// docs/V1-DEFINITION-OF-DONE.md; until a deposit wallet's activation path
// creates and verifies one, the honest answer is that this replica takes no
// issued deposits.
//
// This says what this PROCESS composed, not what any particular asset may do.
// An issued currency is still admitted inert and enabled by a separate audited
// act, its issuer must be approved first, and every payment is refused unless
// both ends' trust lines have been observed.
func (c *xrplChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil {
		return nil
	}
	networkID := constants.GetXRPLBlockchainID(c.network())
	return []repositories.RuntimeAssetCapability{
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardNative,
			AllowlistRevision: c.assetRevision,
			DepositEnabled:    true,
			WithdrawalEnabled: c.withdrawalWorker != nil,
			// The COMPOSED worker, not XRPL_SWEEP_ENABLED. The two can disagree —
			// mainnet refuses the worker outright — and advertising a capability
			// this process did not compose is how a lane looks live and is not.
			SweepEnabled:   c.sweepWorker != nil,
			SweepAssetKeys: c.sweepAssetKeys,
		},
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardXRPLIssued,
			AllowlistRevision: c.assetRevision,
			// No trust line, no deposit. See the comment above.
			DepositEnabled: false,
			// The same decoder and the same worker, so an IOU is paid OUT exactly
			// as XRP is: the destination's own trust line is the merchant's, and
			// xrploutbound refuses the payment unless it has been observed.
			WithdrawalEnabled: c.withdrawalWorker != nil,
		},
	}
}

var (
	_ PublicAssetCapabilityProvider = (*xrplChain)(nil)
	_ ActivationHookProvider        = (*xrplChain)(nil)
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
//
// It lives beside xrpl.go rather than inside it because xrpl.go is already the
// canonical runtime, the history lane and the withdrawal lane; the shape is
// deliberately Solana's, and the differences below are the ones the chain
// forces rather than stylistic ones.

const (
	maximumXRPLSweepLeaseDuration    = 5 * time.Minute
	maximumXRPLSweepScheduleDuration = 24 * time.Hour
	maximumXRPLSweepPageSize         = 1000

	// xrplSweepProviderID labels every observation, quote and submit this lane
	// records. It is distinct from the withdrawal lane's "xrpl-jsonrpc" so an
	// audit can tell which lane produced a row even though both talk to the same
	// node through the same client.
	xrplSweepProviderID = "xrpl-sweep-jsonrpc"

	// xrplSweepSignerKeyReferenceLabel names the ONE role this lane resolves. An
	// XRPL Payment names one account, which signs it and burns its fee, so unlike
	// Solana there is no treasury label — the treasury is only the destination.
	xrplSweepSignerKeyReferenceLabel = "xrpl-sweep-source"
	// xrplSweepSignerKeyVersion names the derivation contract, not the key. It
	// changes only if the way an address is derived from a key changes.
	xrplSweepSignerKeyVersion = "xrpl-address-v1"
)

// xrplSweepPolicyConfig is the per-asset policy entry for
// XRPL_SWEEP_POLICIES_JSON.
//
// It carries no namespace or reference: those are the deployment's, supplied
// from the network this chain composed. The only asset key XRPL admits today is
// "native" — an issued currency is amount_model 'xrpl_decimal' with NULL
// decimals, which no sweep selector admits, so a policy naming one is refused at
// PolicySet construction rather than starting a lane that claims nothing.
type xrplSweepPolicyConfig struct {
	AssetKey             string                   `json:"asset_key"`
	MinimumSweepAmount   string                   `json:"minimum_sweep_amount"`
	RetainAmount         string                   `json:"retain_amount"`
	ObservationMaxAge    evmSweepDurationOverride `json:"observation_max_age"`
	ReferenceMaxBlockGap *int64                   `json:"reference_max_block_gap"`
	ProviderQuoteMaxAge  evmSweepDurationOverride `json:"provider_quote_max_age"`
}

// resolveXRPLSweepPolicies validates the consolidation configuration and returns
// the policy set, plus whether consolidation is actually on.
//
// # The retain amount is NOT the reserve, and both are required
//
// RetainAmount here is the operator's own choice about what to leave behind on
// top of the ledger's reserve. The reserve itself is read from the chain per
// account and added by the planner, because it moves with the account's
// owner_count and with network amendments — a configured value would be wrong
// for every account that holds a trust line, and wrong in the direction that
// burns a fee for nothing.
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
		// A policy present with the switch off is a configuration mistake worth
		// naming: the operator believes consolidation is configured and it is not.
		if len(entries) != 0 {
			return evmsweep.PolicySet{}, false, errors.New(
				"XRPL sweep policies require XRPL_SWEEP_ENABLED=true",
			)
		}
		set, err := evmsweep.NewPolicySet(nil)
		return set, false, err
	}
	if config.LeaseDuration.Microseconds() <= 0 ||
		config.LeaseDuration > maximumXRPLSweepLeaseDuration {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"XRPL sweep lease duration must be positive and no greater than %s",
			maximumXRPLSweepLeaseDuration,
		)
	}
	if config.PlanningPageSize <= 0 || config.PlanningPageSize > maximumXRPLSweepPageSize {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"XRPL sweep planning page size must be between 1 and %d",
			maximumXRPLSweepPageSize,
		)
	}
	if config.NodeTimeout.Microseconds() <= 0 ||
		config.BroadcastTimeout.Microseconds() <= 0 {
		return evmsweep.PolicySet{}, false, errors.New(
			"XRPL sweep node and broadcast timeouts must both be positive",
		)
	}
	if config.NodeTimeout >= config.LeaseDuration ||
		config.BroadcastTimeout >= config.LeaseDuration {
		return evmsweep.PolicySet{}, false, errors.New(
			"XRPL sweep node and broadcast timeouts must each be shorter than the lease",
		)
	}
	// The broadcast holds the sweep session row FOR UPDATE while it submits, and
	// a concurrent reservation for a different item of the same session waits on
	// that row inside its own node budget. Requiring the broadcast budget to fit
	// inside the reservation budget makes that wait survivable; it does not make
	// the two concurrent. The same coupling is documented at length in
	// tron_sweep_config.go, and the fix (narrowing that lock) is shared work.
	if config.BroadcastTimeout >= config.NodeTimeout {
		return evmsweep.PolicySet{}, false, fmt.Errorf(
			"XRPL sweep broadcast timeout (%s) must be shorter than the node timeout "+
				"(%s): a broadcast holds the sweep session row while it submits, and a "+
				"concurrent reservation waits on that row within its own node budget",
			config.BroadcastTimeout, config.NodeTimeout,
		)
	}
	// The offered fee, validated here as well as in NewXRPLPlanningNetwork. This
	// is the reading an operator can act on: a startup failure naming the
	// setting, rather than one naming a fee ceiling.
	if config.FeeDrops <= 0 {
		return evmsweep.PolicySet{}, false, errors.New(
			"XRPL_SWEEP_FEE_DROPS must be positive: a zero fee would quote a " +
				"consolidation as costing nothing and offer the ledger less than the " +
				"reference cost, so it would never be included",
		)
	}
	if err := validateXRPLSweepIntervals(config); err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	if err := validateXRPLSweepFreshness(
		config.ObservationMaxAge, config.ReferenceMaxBlockGap, config.ProviderQuoteMaxAge,
	); err != nil {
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
			// Namespace and Reference identify the network; ChainID stays zero,
			// which is what the schema's chain-identity pairing requires off
			// EIP-155. Setting it to anything would make the policy unmatchable and
			// the lane silently idle.
			Namespace:            "xrpl",
			Reference:            reference,
			AssetKey:             entry.AssetKey,
			MinimumSweepAmount:   entry.MinimumSweepAmount,
			RetainAmount:         entry.RetainAmount,
			ObservationMaxAge:    config.ObservationMaxAge,
			ReferenceMaxBlockGap: config.ReferenceMaxBlockGap,
			ProviderQuoteMaxAge:  config.ProviderQuoteMaxAge,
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
	set, err := evmsweep.NewPolicySet(policies)
	if err != nil {
		return evmsweep.PolicySet{}, false, err
	}
	return set, true, nil
}

func validateXRPLSweepIntervals(config evmsweep.XRPLSweepTaskConfig) error {
	for _, interval := range []struct {
		name  string
		value time.Duration
	}{
		{"XRPL_SWEEP_SESSION_POLL_INTERVAL", config.SessionPollInterval},
		{"XRPL_SWEEP_PLANNING_POLL_INTERVAL", config.PlanningPollInterval},
		{"XRPL_SWEEP_RESERVE_POLL_INTERVAL", config.ReservePollInterval},
		{"XRPL_SWEEP_BROADCAST_POLL_INTERVAL", config.BroadcastPollInterval},
		{"XRPL_SWEEP_SETTLEMENT_POLL_INTERVAL", config.SettlementPollInterval},
		{"XRPL_SWEEP_RECOVERY_POLL_INTERVAL", config.RecoveryPollInterval},
	} {
		if interval.value.Microseconds() <= 0 ||
			interval.value > maximumXRPLSweepScheduleDuration {
			return fmt.Errorf(
				"%s must be positive and no greater than %s",
				interval.name, maximumXRPLSweepScheduleDuration,
			)
		}
	}
	return nil
}

func validateXRPLSweepFreshness(
	observationMaxAge time.Duration,
	referenceMaxBlockGap int64,
	providerQuoteMaxAge time.Duration,
) error {
	if observationMaxAge < evmsweep.MinimumObservationMaxAge ||
		observationMaxAge > evmsweep.MaximumObservationMaxAge {
		return fmt.Errorf(
			"XRPL sweep observation maximum age must be between %s and %s",
			evmsweep.MinimumObservationMaxAge, evmsweep.MaximumObservationMaxAge,
		)
	}
	// The gap is counted in the canonical scanner's own POSITION, which on this
	// chain is a LEDGER INDEX. Ledgers close about every four seconds and none is
	// ever skipped, so the count converts cleanly to wall clock — unlike Solana's
	// slots, which advance on a skipped leader.
	if referenceMaxBlockGap < evmsweep.MinimumReferenceMaxBlockGap ||
		referenceMaxBlockGap > evmsweep.MaximumReferenceMaxBlockGap {
		return fmt.Errorf(
			"XRPL sweep reference maximum block gap must be between %d and %d",
			evmsweep.MinimumReferenceMaxBlockGap, evmsweep.MaximumReferenceMaxBlockGap,
		)
	}
	if providerQuoteMaxAge < evmsweep.MinimumProviderQuoteMaxAge ||
		providerQuoteMaxAge > evmsweep.MaximumProviderQuoteMaxAge {
		return fmt.Errorf(
			"XRPL sweep provider quote maximum age must be between %s and %s",
			evmsweep.MinimumProviderQuoteMaxAge, evmsweep.MaximumProviderQuoteMaxAge,
		)
	}
	// A quote may not outlive the observation it was taken against, or a plan
	// would pin a fee ceiling derived from a ledger the observation itself
	// already considers too old to trust.
	if providerQuoteMaxAge > observationMaxAge {
		return errors.New(
			"XRPL sweep provider quote maximum age must not exceed observation maximum age",
		)
	}
	return nil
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

// parseXRPLSweepPolicies decodes strictly: unknown fields, duplicate members and
// trailing data are all refused.
//
// Strictness is what makes a typo a startup failure instead of a silent default.
// A misspelled "retain_amount" that decoded to the zero value would consolidate
// an address down to its bare reserve, and nothing about the resulting plan
// would look wrong.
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

// xrplBIP32KeyGenerator is the slice of the wallet package this resolver needs.
// It is an interface so a test can drive the resolver without a mnemonic, and
// narrow so nothing else about key generation leaks into this boundary.
type xrplBIP32KeyGenerator interface {
	CreateBIP32Key(
		coinType uint32, account uint32, chain uint32, addressIndex uint32,
	) (*hdkeychain.ExtendedKey, error)
}

// registryXRPLSweepSourceSignerResolver derives the key for one XRPL
// consolidation identity and returns it wrapped, never raw.
//
// It serves ONE role. An XRPL Payment names one account, which signs it and
// burns its fee, so only the deposit wallet's key is ever needed — and a
// treasury identity reaching here is a bug, refused rather than served.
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

// ResolveXRPLSourceSigner derives the key and proves it owns the recorded
// address before returning it.
//
// The order matters. The identity is validated first, then the key derived, then
// the DERIVED address compared against the one the identity recorded. Deriving
// first and trusting the result would mean a wallet index that had been
// re-pointed produced a valid signer for the wrong address — and because the
// SDK signs whatever Account map it is handed, the transaction would be rejected
// as tefBAD_AUTH only after this lane had recorded it as sent.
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
	// The SAME construction the wallet manager uses, reached through the same
	// helper. Deriving the classic address a second way here is how two spellings
	// of one account appear.
	signer, err := xrploutbound.NewKeySigner(xrplwallet.FromBip32Key(key))
	if err != nil {
		return evmsweep.ResolvedXRPLSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	// Compared EXACTLY. Base58check is case-significant, so a folded comparison
	// here would accept an address that is not this key's.
	if signer.Address() != identity.SourceAddress {
		return evmsweep.ResolvedXRPLSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	// The reference records WHICH key without revealing it, and must be lowercase
	// throughout. Every component is a UUID or a number, so no base58 address
	// (and therefore no significant case) enters it.
	//
	// There is no chain-id component, unlike the EVM reference: XRPL has none,
	// and writing a zero would read as "chain zero" rather than "not applicable".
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

// validIdentity re-checks every field the resolver is entitled to check.
//
// The ROLE must be the deposit wallet. An XRPL consolidation is signed by the
// account the money leaves and by nothing else, so a treasury identity reaching
// here means a leg kind this lane does not have — and serving it would hand out
// the treasury's key for a transaction nobody planned.
//
// The EIP-155 chain id must be ZERO. A non-zero value would mean the identity
// was built for an EVM network, and returning an XRPL key for it would sign
// bytes no EVM node accepts — or worse, pass a secp256k1 key into a signing path
// where the chain id is a real replay fence.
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
