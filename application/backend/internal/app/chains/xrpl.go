package chains

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	xrpl_rpc "github.com/Peersyst/xrpl-go/xrpl/rpc"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/provisioning"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	xrplruntimeassets "fiatless/internal/chainsync/xrpl/runtimeassets"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/historybackfill"
	historyxrpl "fiatless/internal/historybackfill/xrpl"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	xrpl_routes "fiatless/internal/routes/xrpl"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"
	"fiatless/internal/wallets/xrpl"
	"fiatless/internal/xrploutbound"
	xrpl_client "fiatless/pkg/blockchains/xrpl/client"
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
	HistoryTaskTimeout     time.Duration `env:"XRPL_HISTORY_TASK_TIMEOUT, default=120s"`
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

	// The bounded history lane. All three are assigned together in Provision,
	// after the canonical runtime has provisioned: the boundary a history job
	// freezes IS that runtime's checkpoint, so there is nothing to enqueue
	// against before it exists.
	historyWorker    *historybackfill.Worker
	historyHook      *historybackfill.ActivationEnqueuer
	historyNetworkID uuid.UUID
}

// Provision composes and provisions the canonical XRPL runtime when
// XRPL_CANONICAL_ENABLED is set. It runs after Init and before any worker
// starts, satisfying chains.Provisioner, and is idempotent.
func (c *xrplChain) Provision(ctx context.Context) error {
	if !c.cfg.Canonical.Enabled {
		return requireCanonicalOnMainnet(
			"XRPL", c.cfg.Mode, c.cfg.Canonical.Enabled, "XRPL_CANONICAL_ENABLED")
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
		// No consolidation lane exists for XRPL.
		SweepEnabled: false,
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
	c.historyWorker, c.historyHook, c.historyNetworkID = worker, hook, networkID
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
		Timeout:    c.cfg.HistoryTaskTimeout,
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

func (c *xrplChain) RegisterRoutes(router *mux.Router) {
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
// Both standards are advertised now. The decoder reads RippleState deltas and
// xrploutbound's claim query admits asset.standard = 'xrpl_issued', so an issued
// currency is visible to both halves — and leaving it out here would make the
// whole lane unreachable however the operator configured it, because admission
// ANDs this capability with the database flag and CreateQueuedWithdrawal is the
// only writer of withdrawals rows.
//
// This says what this PROCESS composed, not what any particular asset may do.
// An issued currency is still admitted inert and enabled by a separate audited
// act, its issuer must be approved first, and every payment is refused unless
// both ends' trust lines have been observed. Provisioning a deposit wallet's
// trust line is an operator job out of band; see migration 93.
func (c *xrplChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil {
		return nil
	}
	networkID := constants.GetXRPLBlockchainID(c.network())
	return []repositories.RuntimeAssetCapability{
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardNative,
			DepositEnabled:    true,
			WithdrawalEnabled: c.withdrawalWorker != nil,
		},
		{
			NetworkID: networkID,
			Standard:  models.AssetStandardXRPLIssued,
			// The same decoder and the same worker, so an IOU is decoded and paid
			// out exactly as XRP is.
			DepositEnabled:    true,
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
