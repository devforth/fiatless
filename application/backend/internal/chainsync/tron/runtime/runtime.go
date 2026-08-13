// Package runtime composes Tron's canonical ingestion: the live scanner, the
// confirmation worker and the checkpoint watchdog, over the chain-neutral
// machinery in chainsync/scan.
//
// It is deliberately small. Everything durable — the lease, the cursor, reorg
// rewind, the checkpoint advance, confirmation progress, the health watchdog —
// is shared with EVM. What lives here is only Tron's composition: which node to
// read, which stream to own, and how often to poll.
//
// Disabled by default. A deployment opts in explicitly, and the bundle refuses
// to start rather than run partially configured.
package runtime

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/checkpointhealth"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/tron"
	"fiatless/internal/chainsync/tron/live"
	"fiatless/internal/chainsync/tron/runtimeassets"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/historybackfill"
	historytron "fiatless/internal/historybackfill/tron"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Tron's own published network identifiers, derived from each network's genesis
// block. They are this runtime's CAIP-2 references.
const (
	MainnetReference = "0x2b6653dc"
	NileReference    = "0xcd8690dc"
	ShastaReference  = "0x94a9059e"

	// Namespace is Tron's CAIP-2 namespace.
	Namespace = "tron"

	// NativeDecimals is TRX's scale: 1 TRX is 1_000_000 SUN.
	NativeDecimals = 6

	provisioningReason = "canonical Tron provisioning"
	// Deliberately names no network. This string is written verbatim onto the
	// native asset's lifecycle row for whichever network is provisioned, so a
	// value like "tron-testnet" would record testnet provenance on a mainnet
	// asset. Which network it is belongs to the CAIP-2 identity row, which
	// records it correctly and is now verified against the node.
	verificationSource = "provisioning:tron"
)

// Config is every bounded knob this runtime exposes. Zero values take the
// defaults below, and every relationship between them is validated once at
// construction so a misconfigured deployment fails at startup rather than
// mid-block.
type Config struct {
	// Enabled gates the whole runtime. Default ON: it is the only ingestion
	// path this chain has, so a deployment that turns it off records nothing
	// while appearing healthy — which is why the composition root refuses it
	// (see requireCanonical) rather than starting idle.
	Enabled bool `env:"TRON_CANONICAL_ENABLED, default=true"`
	// Owner identifies this replica in the durable scanner lease.
	Owner string `env:"TRON_CANONICAL_OWNER"`
	// RequiredConfirmations is the count-based policy seeded at provisioning.
	// Tron's SR consensus solidifies a block after roughly 19 confirmations;
	// the default leaves margin above that.
	RequiredConfirmations int64 `env:"TRON_CANONICAL_CONFIRMATIONS, default=25"`
	// MaxReorgDepth bounds how far the scanner will rewind before halting for
	// an operator. A fork deeper than this is not a reorg, it is an incident.
	MaxReorgDepth uint64 `env:"TRON_CANONICAL_MAX_REORG_DEPTH, default=64"`

	ScannerPollInterval  time.Duration `env:"TRON_SCANNER_POLL_INTERVAL, default=3s"`
	ScannerDrainTimeout  time.Duration `env:"TRON_SCANNER_DRAIN_TIMEOUT, default=60s"`
	ScannerLeaseDuration time.Duration `env:"TRON_SCANNER_LEASE_DURATION, default=90s"`
	ScannerStaleAfter    time.Duration `env:"TRON_SCANNER_STALE_AFTER, default=5m"`
	LiveDrainMaxSteps    int           `env:"TRON_LIVE_DRAIN_MAX_STEPS, default=25"`

	ConfirmationPollInterval         time.Duration `env:"TRON_CONFIRMATION_POLL_INTERVAL, default=5s"`
	ConfirmationTimeout              time.Duration `env:"TRON_CONFIRMATION_TIMEOUT, default=60s"`
	ConfirmationDrainMaxTransactions int           `env:"TRON_CONFIRMATION_DRAIN_MAX_TRANSACTIONS, default=200"`

	// History bounds the wallet backfill lane. Defaults keep it gentle: a
	// bounded import competes with the live scanner for the same node.
	CheckpointMaximumAge   time.Duration `env:"TRON_CHECKPOINT_MAXIMUM_AGE, default=10m"`
	HistoryMaximumAttempts int           `env:"TRON_HISTORY_MAXIMUM_ATTEMPTS, default=10"`
	HistoryTaskTimeout     time.Duration `env:"TRON_HISTORY_TASK_TIMEOUT"`
	// ExistingWalletEnrollmentLimit bounds how many pre-cutover deposit wallets
	// one history cycle enrolls. It exists so a deployment cutting over with a
	// large existing address book converges gradually instead of freezing the
	// lane behind one enormous transaction.
	ExistingWalletEnrollmentLimit int `env:"TRON_EXISTING_WALLET_ENROLLMENT_LIMIT, default=100"`
	History                       historybackfill.Config

	WatchdogPollInterval time.Duration `env:"TRON_WATCHDOG_POLL_INTERVAL, default=30s"`
	WatchdogTimeout      time.Duration `env:"TRON_WATCHDOG_TIMEOUT, default=30s"`
}

// Network is the single Tron network this runtime serves. TRC-20 assets are not
// provisioned here: like EVM, a token becomes canonical through the asset
// admission path, which publishes a superseding allowlist revision. The decoder
// already understands TRC-20 and starts emitting those events as soon as an
// asset is admitted.
type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// Signer is the custody identity this network signs with, recorded once and
	// immutably in chain_signer_bindings. Optional, and nil means deposit-only:
	// that table is an inner join in withdrawal admission, so without it every
	// withdrawal on this network is refused as "not admitted" — the same error
	// an allowlist miss produces.
	Signer *provisioning.SignerBinding
	// SweepEnabled makes the native asset eligible for consolidation. The flag
	// has no other writer, and every sweep claim query requires it, so leaving
	// it false means the lane runs its full schedule and selects nothing.
	SweepEnabled bool

	// HistoryDiscovery answers "which blocks has this address appeared in",
	// which is the one question a node cannot. Optional: nil composes no
	// history lane, and the wallets of a deployment without one stay at
	// history_sync_status = 'pending' forever — which the sweep lane requires
	// to be 'completed', so leaving it nil disables Tron consolidation.
	HistoryDiscovery historytron.Discovery
}

// Bundle is immutable after construction.
type Bundle struct {
	db      *gorm.DB
	network Network
	// rpc is retained past construction for the genesis check in Provision. The
	// source alone cannot answer it: it only ever reads forward from a cursor.
	rpc    tron.RPC
	source live.Source
	writer live.Writer
	// canonicalWriter is the same value as writer, kept concrete because the
	// history page writer needs the type the interface hides.
	canonicalWriter *canonical.Writer
	scanner         *live.Scanner
	watchdog        *checkpointhealth.Watchdog
	processor       *confirmationworker.Processor
	config          Config
	provisioned     bool
	requiredConf    int64

	// Composed in Provision, not New: the history adapter needs the decoder,
	// and the decoder is pinned to an allowlist revision that does not exist
	// until Provision seeds it.
	historyWorker *historybackfill.Worker
	activation    *historybackfill.ActivationEnqueuer
	// historyTaskTimeout is the resolved, validated task deadline.
	historyTaskTimeout time.Duration
}

var ErrDisabled = errors.New("canonical Tron runtime is disabled")

// New composes the runtime. It returns (nil, nil) when the runtime is disabled,
// which is the ordinary case for a deployment that does not run Tron.
func New(db *gorm.DB, rpc tron.RPC, network Network, config Config) (*Bundle, error) {
	if !config.Enabled {
		return nil, nil
	}
	if db == nil || rpc == nil {
		return nil, errors.New("canonical Tron runtime requires a database and a node RPC")
	}
	if network.BlockchainID == uuid.Nil {
		return nil, errors.New("canonical Tron runtime requires a blockchain ID")
	}
	switch network.Reference {
	case MainnetReference, NileReference, ShastaReference:
	default:
		return nil, fmt.Errorf(
			"canonical Tron runtime does not recognise network reference %q", network.Reference)
	}
	if err := validate(&config); err != nil {
		return nil, err
	}

	source, err := tron.NewRPCSource(rpc, tron.RPCSourceConfig{})
	if err != nil {
		return nil, fmt.Errorf("compose Tron source: %w", err)
	}
	// Tron addresses are case-sensitive base58check, so the canonical writer
	// must compare them exactly. Folding case here would let two distinct
	// addresses collide onto one balance.
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(network.BlockchainID, canonical.AddressExact))
	if err != nil {
		return nil, fmt.Errorf("compose Tron canonical writer: %w", err)
	}
	processor, err := confirmationworker.NewProcessor(db, config.Owner)
	if err != nil {
		return nil, fmt.Errorf("compose Tron confirmation processor: %w", err)
	}

	// The scanner is deliberately not built here. Its decoder comes from the
	// activated allowlist revision, and on a fresh deployment that revision does
	// not exist until Provision seeds it.
	return &Bundle{
		db: db, network: network, rpc: rpc, source: source, writer: writer,
		canonicalWriter: writer,
		processor:       processor, config: config,
		requiredConf: config.RequiredConfirmations,
	}, nil
}

// ErrNetworkMismatch means the node is not serving this runtime's network.
var ErrNetworkMismatch = errors.New("Tron node serves a different network")

// verifyGenesis refuses a node that is not serving this runtime's network.
//
// Tron's network identifier IS the last four bytes of its genesis block id, so
// the node proves its own identity in one call against a value this package
// already holds — no lookup table that can drift.
//
// Nothing else on the path checks. A mainnet-configured deployment pointed at
// Nile — a copy-pasted node URL, or a node restarted against the wrong network —
// would provision a mainnet CAIP-2 identity, ingest Nile's blocks into it, and
// credit testnet TRX as real deposits. No error anywhere, and the identity row is
// immutable once written.
func (b *Bundle) verifyGenesis(ctx context.Context) error {
	block, err := b.rpc.GetBlockByNum(ctx, 0)
	if err != nil {
		return fmt.Errorf("read Tron genesis block: %w", err)
	}
	if block == nil || len(block.Blockid) != 32 {
		return fmt.Errorf("%w: node returned a %d byte genesis block id",
			ErrNetworkMismatch, len(block.GetBlockid()))
	}
	reference := "0x" + hex.EncodeToString(block.Blockid[28:])
	if reference != b.network.Reference {
		return fmt.Errorf("%w: node genesis identifies %s, this runtime serves %s",
			ErrNetworkMismatch, reference, b.network.Reference)
	}
	return nil
}

// Provision seeds the network's immutable canonical configuration and
// establishes the scanner's checkpoint. It must succeed before Tasks are
// scheduled; a runtime that has not provisioned contributes no tasks.
func (b *Bundle) Provision(ctx context.Context) error {
	if b == nil {
		return ErrDisabled
	}
	// Before anything durable is written. Provisioning creates an IMMUTABLE
	// CAIP-2 identity row, so a wrong node caught after this point leaves a
	// permanent mainnet identity over testnet data.
	if err := b.verifyGenesis(ctx); err != nil {
		return err
	}
	if err := provisioning.Seed(ctx, b.db, []provisioning.Network{{
		BlockchainID: b.network.BlockchainID,
		Namespace:    Namespace, Reference: b.network.Reference,
		NativeDecimals: NativeDecimals, RequiredConfirmations: b.requiredConf,
		ProvisioningReason: provisioningReason, VerificationSource: verificationSource,
		Signer: b.network.Signer, SweepEnabled: b.network.SweepEnabled,
	}}, b.config.Owner); err != nil {
		return fmt.Errorf("provision canonical Tron configuration: %w", err)
	}

	// The decoder is pinned to the activated allowlist revision, so an admitted
	// TRC-20 asset is parsed from the moment it is activated and the scanner's
	// cursor is bound to exactly one parsing contract.
	snapshot, err := runtimeassets.Load(ctx, b.db, b.network.BlockchainID)
	if err != nil {
		return fmt.Errorf("load canonical Tron assets: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return fmt.Errorf("compose canonical Tron decoder: %w", err)
	}
	scanner, err := live.NewScanner(b.db, b.source, decoder, b.writer, live.Config{
		BlockchainID: b.network.BlockchainID, AllowlistRevision: snapshot.Revision,
		Owner: b.config.Owner, Provider: "tron-grpc",
		LeaseDuration: b.config.ScannerLeaseDuration,
		MaxReorgDepth: b.config.MaxReorgDepth,
		// The confirmation worker owns reorg posting reversal for Tron exactly
		// as it does for EVM.
		ReorgProjector: b.processor,
	})
	if err != nil {
		return fmt.Errorf("compose canonical Tron scanner: %w", err)
	}
	if err := b.composeHistory(decoder); err != nil {
		return err
	}
	watchdog, err := checkpointhealth.NewWatchdog(
		b.db, b.network.BlockchainID, live.Stream, b.config.ScannerStaleAfter)
	if err != nil {
		return fmt.Errorf("compose canonical Tron checkpoint watchdog: %w", err)
	}
	if _, err := live.ProvisionAll(ctx, scanner); err != nil {
		return fmt.Errorf("provision canonical Tron checkpoint: %w", err)
	}
	b.scanner, b.watchdog = scanner, watchdog
	b.provisioned = true
	return nil
}

// Ready reports whether the runtime has provisioned and may contribute tasks.
func (b *Bundle) Ready() bool { return b != nil && b.provisioned }

// NetworkID is the blockchain this runtime serves.
func (b *Bundle) NetworkID() uuid.UUID {
	if b == nil {
		return uuid.Nil
	}
	return b.network.BlockchainID
}

// Tasks returns the three durable loops: ingest, confirm, and watch for a
// stalled cursor. An unprovisioned bundle contributes none, so a partially
// composed runtime can never half-run.
func (b *Bundle) Tasks() []tasks.Task {
	if !b.Ready() {
		return nil
	}
	liveCycle := b.config.ScannerPollInterval
	confirmationCycle := b.config.ConfirmationPollInterval
	watchdogCycle := b.config.WatchdogPollInterval
	networkID := b.network.BlockchainID
	return []tasks.Task{
		{
			Name:    "canonical-tron-live-" + networkID.String(),
			Timeout: b.config.ScannerDrainTimeout, CycleDelay: &liveCycle,
			Do: func(ctx context.Context) error {
				_, err := live.Drain(ctx, b.scanner, b.config.LiveDrainMaxSteps)
				return err
			},
		},
		{
			Name:    "canonical-tron-confirmation-" + networkID.String(),
			Timeout: b.config.ConfirmationTimeout, CycleDelay: &confirmationCycle,
			Do: func(ctx context.Context) error {
				_, err := confirmationworker.Drain(
					ctx, b.processor, networkID, live.Stream,
					b.config.ConfirmationDrainMaxTransactions,
				)
				return err
			},
		},
		{
			Name:    "canonical-tron-watchdog-" + networkID.String(),
			Timeout: b.config.WatchdogTimeout, CycleDelay: &watchdogCycle,
			Do: func(ctx context.Context) error {
				_, err := b.watchdog.RunOnce(ctx)
				return err
			},
		},
	}
}

// validate enforces the relationships between knobs. The important ones are the
// two that can lose money or stall the cursor silently: a drain that outlives
// its own lease would let a second replica commit the same block, and a stale
// threshold below the poll interval would make the watchdog alarm constantly.
func validate(config *Config) error {
	if config.Owner == "" {
		return errors.New("canonical Tron runtime requires a lease owner")
	}
	if len(config.Owner) > 255 {
		return errors.New("canonical Tron lease owner exceeds 255 characters")
	}
	if config.RequiredConfirmations <= 0 || config.RequiredConfirmations > 10_000 {
		return errors.New("canonical Tron confirmations must be between 1 and 10000")
	}
	if config.MaxReorgDepth == 0 || config.MaxReorgDepth > 100_000 {
		return errors.New("canonical Tron maximum reorg depth must be between 1 and 100000")
	}
	for name, value := range map[string]time.Duration{
		"TRON_SCANNER_POLL_INTERVAL":      config.ScannerPollInterval,
		"TRON_SCANNER_DRAIN_TIMEOUT":      config.ScannerDrainTimeout,
		"TRON_SCANNER_LEASE_DURATION":     config.ScannerLeaseDuration,
		"TRON_SCANNER_STALE_AFTER":        config.ScannerStaleAfter,
		"TRON_CONFIRMATION_POLL_INTERVAL": config.ConfirmationPollInterval,
		"TRON_CONFIRMATION_TIMEOUT":       config.ConfirmationTimeout,
		"TRON_WATCHDOG_POLL_INTERVAL":     config.WatchdogPollInterval,
		"TRON_WATCHDOG_TIMEOUT":           config.WatchdogTimeout,
	} {
		if value <= 0 {
			return fmt.Errorf("%s must be positive", name)
		}
	}
	if config.ScannerDrainTimeout >= config.ScannerLeaseDuration {
		return errors.New(
			"TRON_SCANNER_DRAIN_TIMEOUT must be shorter than TRON_SCANNER_LEASE_DURATION")
	}
	if config.ScannerStaleAfter <= config.ScannerPollInterval {
		return errors.New(
			"TRON_SCANNER_STALE_AFTER must exceed TRON_SCANNER_POLL_INTERVAL")
	}
	if config.LiveDrainMaxSteps <= 0 || config.LiveDrainMaxSteps > 10_000 {
		return errors.New("TRON_LIVE_DRAIN_MAX_STEPS must be between 1 and 10000")
	}
	if config.ConfirmationDrainMaxTransactions <= 0 ||
		config.ConfirmationDrainMaxTransactions > 10_000 {
		return errors.New(
			"TRON_CONFIRMATION_DRAIN_MAX_TRANSACTIONS must be between 1 and 10000")
	}
	if config.ExistingWalletEnrollmentLimit == 0 {
		config.ExistingWalletEnrollmentLimit = 100
	}
	if config.ExistingWalletEnrollmentLimit < 1 ||
		config.ExistingWalletEnrollmentLimit > 10_000 {
		return errors.New(
			"TRON_EXISTING_WALLET_ENROLLMENT_LIMIT must be between 1 and 10000")
	}
	return nil
}

// composeHistory builds the bounded history lane.
//
// It runs inside Provision because the adapter needs the decoder, and the
// decoder is pinned to the allowlist revision Provision has just seeded.
// Composing it in New would either capture a revision that does not exist yet
// or build a second decoder that could drift from the scanner's.
//
// A nil discovery source composes nothing and is not an error: a deployment
// without Tronscan credentials runs deposits and withdrawals normally. What it
// cannot do is consolidate, because the sweep lane selects only wallets at
// history_sync_status = 'completed' and nothing else advances that column.
func (b *Bundle) composeHistory(decoder *tron.Decoder) error {
	if b.network.HistoryDiscovery == nil {
		return nil
	}
	adapter, err := historytron.NewAdapter(
		b.network.BlockchainID, b.network.HistoryDiscovery, b.source, decoder,
		mustAssetLoader(b.db), historytron.Config{},
	)
	if err != nil {
		return fmt.Errorf("compose Tron history adapter: %w", err)
	}
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		return fmt.Errorf("compose Tron history registry: %w", err)
	}
	pageWriter, err := historybackfill.NewCanonicalPageWriter(b.canonicalWriter)
	if err != nil {
		return fmt.Errorf("compose Tron history page writer: %w", err)
	}
	store, err := historybackfill.NewSQLStore(b.db, pageWriter)
	if err != nil {
		return fmt.Errorf("compose Tron history store: %w", err)
	}
	worker, err := historybackfill.NewWorker(store, registry, b.config.History)
	if err != nil {
		return fmt.Errorf("compose Tron history worker: %w", err)
	}
	activation, err := historybackfill.NewActivationEnqueuer(historybackfill.TronActivationPlan(
		b.network.BlockchainID, b.config.CheckpointMaximumAge, b.config.HistoryMaximumAttempts,
	))
	if err != nil {
		return fmt.Errorf("compose Tron history activation plan: %w", err)
	}
	// One rule for all five families: a task deadline that cannot outlast an
	// attempt plus the budget for recording its outcome is refused here, at
	// Provision, rather than clamped every cycle at runtime.
	taskTimeout, err := b.config.History.ResolveTaskTimeout(b.config.HistoryTaskTimeout)
	if err != nil {
		return fmt.Errorf("TRON_HISTORY_TASK_TIMEOUT: %w", err)
	}
	b.historyWorker, b.activation, b.historyTaskTimeout = worker, activation, taskTimeout
	return nil
}

func mustAssetLoader(db *gorm.DB) historytron.AssetLoader {
	loader, err := historytron.NewSQLAssetLoader(db)
	if err != nil {
		// Unreachable: the database is non-nil by the time Provision runs, and
		// New already refused a nil one.
		panic(err)
	}
	return loader
}

// ActivationHook freezes H and enqueues an H-bounded history job inside the
// wallet-allocation transaction.
//
// Returning nil when there is no history lane is the contract the composition
// root expects, and it is why a Tron deployment without Tronscan credentials
// allocates wallets normally rather than failing.
func (b *Bundle) ActivationHook() walletallocation.ActivationHook {
	if b == nil || !b.provisioned || b.activation == nil {
		return nil
	}
	return b.activation
}

// HistoryTask is the bounded import loop. Nil when no history lane exists, so a
// deployment without one schedules nothing rather than polling an empty queue.
//
// It enrolls pre-cutover wallets as well as draining pages. Without that half,
// only wallets allocated after this runtime was switched on ever reach
// history_sync_status = 'completed', and every address that already existed is
// silently excluded from consolidation for the life of the deployment.
func (b *Bundle) HistoryTask() *tasks.Task {
	if b == nil || !b.Ready() || b.historyWorker == nil || b.activation == nil {
		return nil
	}
	cycle := b.historyWorker.Config().PollPeriod
	networks := []uuid.UUID{b.network.BlockchainID}
	return &tasks.Task{
		Name:       "canonical-tron-history-" + b.network.BlockchainID.String(),
		Timeout:    b.historyTaskTimeout,
		CycleDelay: &cycle,
		Do: func(ctx context.Context) error {
			return historybackfill.DrainWithEnrollment(
				ctx, b.db, b.activation, b.historyWorker,
				networks, b.config.ExistingWalletEnrollmentLimit)
		},
	}
}
