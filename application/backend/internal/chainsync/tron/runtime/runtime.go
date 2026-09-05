// Package runtime is Tron's canonical ingestion: the shared runtime in
// chainsync/runtime over a Tron gRPC node, plus the bounded history lane Tron
// composes inside the runtime because its adapter needs the live decoder.
package runtime

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/provisioning"
	chainruntime "fiatless/internal/chainsync/runtime"
	"fiatless/internal/chainsync/tron"
	"fiatless/internal/chainsync/tron/runtimeassets"
	"fiatless/internal/historybackfill"
	historytron "fiatless/internal/historybackfill/tron"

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

	provider = "tron-grpc"
)

// Config is every knob this runtime exposes. Zero values take the defaults
// below; the relationships between them are validated at construction so a
// misconfigured deployment fails at startup rather than mid-block.
type Config struct {
	// Enabled gates the whole runtime. Default ON: the composition root
	// refuses a deployment that turns it off (see requireCanonical).
	Enabled bool   `env:"TRON_CANONICAL_ENABLED, default=true"`
	Owner   string `env:"TRON_CANONICAL_OWNER"`
	// Tron's SR consensus solidifies a block after roughly 19 confirmations;
	// the default leaves margin above that.
	RequiredConfirmations int64 `env:"TRON_CANONICAL_CONFIRMATIONS, default=25"`
	// A fork deeper than this is not a reorg, it is an incident.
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
	// ExistingWalletEnrollmentLimit bounds how many pre-cutover deposit
	// wallets one history cycle enrolls, so a large existing address book
	// converges gradually instead of freezing the lane behind one enormous
	// transaction.
	ExistingWalletEnrollmentLimit int `env:"TRON_EXISTING_WALLET_ENROLLMENT_LIMIT, default=100"`
	History                       historybackfill.Config

	WatchdogPollInterval time.Duration `env:"TRON_WATCHDOG_POLL_INTERVAL, default=30s"`
	WatchdogTimeout      time.Duration `env:"TRON_WATCHDOG_TIMEOUT, default=30s"`
}

func (c Config) shared() chainruntime.Config {
	return chainruntime.Config{
		Owner: c.Owner, RequiredConfirmations: c.RequiredConfirmations, MaxReorgDepth: c.MaxReorgDepth,
		ScannerPollInterval: c.ScannerPollInterval, ScannerDrainTimeout: c.ScannerDrainTimeout,
		ScannerLeaseDuration: c.ScannerLeaseDuration, ScannerStaleAfter: c.ScannerStaleAfter,
		LiveDrainMaxSteps:        c.LiveDrainMaxSteps,
		ConfirmationPollInterval: c.ConfirmationPollInterval, ConfirmationTimeout: c.ConfirmationTimeout,
		ConfirmationDrainMaxTransactions: c.ConfirmationDrainMaxTransactions,
		WatchdogPollInterval:             c.WatchdogPollInterval, WatchdogTimeout: c.WatchdogTimeout,
	}
}

// Network is the single Tron network this runtime serves. TRC-20 assets are
// admitted, not provisioned here.
type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// Signer is the custody identity this network signs with, recorded once
	// and immutably in chain_signer_bindings. Nil means deposit-only: every
	// withdrawal on the network is then refused as "not admitted".
	Signer *provisioning.SignerBinding
	// SweepEnabled makes the native asset eligible for consolidation; every
	// sweep claim query requires it and nothing else writes it.
	SweepEnabled bool

	// HistoryDiscovery answers "which blocks has this address appeared in",
	// which a node cannot. Optional: nil composes no history lane, and the
	// wallets of a deployment without one stay at history_sync_status =
	// 'pending' forever — which the sweep lane requires to be 'completed', so
	// leaving it nil disables Tron consolidation.
	HistoryDiscovery historytron.Discovery
}

// Bundle is immutable after construction.
type Bundle = chainruntime.Bundle[tron.Observation]

var (
	ErrDisabled = chainruntime.ErrDisabled
	// ErrNetworkMismatch means the node is not serving this runtime's network.
	ErrNetworkMismatch = errors.New("Tron node serves a different network")
)

// New composes the runtime. It returns (nil, nil) when the runtime is disabled.
func New(db *gorm.DB, rpc tron.RPC, network Network, config Config) (*Bundle, error) {
	if !config.Enabled {
		return nil, nil
	}
	if db == nil || rpc == nil {
		return nil, errors.New("canonical Tron runtime requires a database and a node RPC")
	}
	if config.ExistingWalletEnrollmentLimit == 0 {
		config.ExistingWalletEnrollmentLimit = 100
	}
	source, err := tron.NewRPCSource(rpc, tron.RPCSourceConfig{})
	if err != nil {
		return nil, fmt.Errorf("compose Tron source: %w", err)
	}
	bundle, err := chainruntime.New(db, chainruntime.Spec[tron.Observation]{
		Name: "tron", Label: "Tron", Namespace: Namespace,
		References:     []string{MainnetReference, NileReference, ShastaReference},
		NativeDecimals: NativeDecimals, Stream: tron.Stream, Provider: provider,
		Source: source,
		VerifyIdentity: func(ctx context.Context) error {
			return verifyGenesis(ctx, rpc, network.Reference)
		},
		LoadAssets: func(ctx context.Context) (chainruntime.Assets[tron.Observation], error) {
			return loadAssets(ctx, db, source, network, config)
		},
	}, chainruntime.Network{
		BlockchainID: network.BlockchainID, Reference: network.Reference,
		Signer: network.Signer, SweepEnabled: network.SweepEnabled,
	}, config.shared())
	if err != nil {
		return nil, err
	}
	if config.ExistingWalletEnrollmentLimit < 1 || config.ExistingWalletEnrollmentLimit > 10_000 {
		return nil, errors.New("TRON_EXISTING_WALLET_ENROLLMENT_LIMIT must be between 1 and 10000")
	}
	return bundle, nil
}

// loadAssets builds the decoder pinned to the activated allowlist revision and,
// when a discovery source is configured, the history lane against the SAME
// decoder — so an admitted TRC-20 asset is parsed identically by live
// ingestion and backfill from the moment it is activated.
func loadAssets(
	ctx context.Context, db *gorm.DB, blocks historytron.BlockSource, network Network, config Config,
) (chainruntime.Assets[tron.Observation], error) {
	var none chainruntime.Assets[tron.Observation]
	snapshot, err := runtimeassets.Load(ctx, db, network.BlockchainID)
	if err != nil {
		return none, fmt.Errorf("load canonical Tron assets: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return none, fmt.Errorf("compose canonical Tron decoder: %w", err)
	}
	history, err := composeHistory(db, blocks, decoder, network, config)
	if err != nil {
		return none, err
	}
	return chainruntime.Assets[tron.Observation]{
		Revision: snapshot.Revision, Decoder: decoder, History: history,
	}, nil
}

// composeHistory builds the bounded history lane. A nil discovery composes
// nothing and is not an error: a deployment without Tronscan credentials runs
// deposits and withdrawals normally; what it cannot do is consolidate.
func composeHistory(
	db *gorm.DB, blocks historytron.BlockSource, decoder *tron.Decoder, network Network, config Config,
) (*chainruntime.History, error) {
	if network.HistoryDiscovery == nil {
		return nil, nil
	}
	// The page writer is a second canonical writer with the runtime's own
	// address mode (Tron addresses are case-sensitive base58check); the writer
	// holds no state, so the two cannot disagree.
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(network.BlockchainID, canonical.AddressExact))
	if err != nil {
		return nil, fmt.Errorf("compose Tron history writer: %w", err)
	}
	loader, err := historytron.NewSQLAssetLoader(db)
	if err != nil {
		return nil, fmt.Errorf("compose Tron history asset loader: %w", err)
	}
	adapter, err := historytron.NewAdapter(
		network.BlockchainID, network.HistoryDiscovery, blocks, decoder, loader, historytron.Config{},
	)
	if err != nil {
		return nil, fmt.Errorf("compose Tron history adapter: %w", err)
	}
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		return nil, fmt.Errorf("compose Tron history registry: %w", err)
	}
	pageWriter, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		return nil, fmt.Errorf("compose Tron history page writer: %w", err)
	}
	store, err := historybackfill.NewSQLStore(db, pageWriter)
	if err != nil {
		return nil, fmt.Errorf("compose Tron history store: %w", err)
	}
	worker, err := historybackfill.NewWorker(store, registry, config.History)
	if err != nil {
		return nil, fmt.Errorf("compose Tron history worker: %w", err)
	}
	activation, err := historybackfill.NewActivationEnqueuer(historytron.ActivationPlan(
		network.BlockchainID, config.CheckpointMaximumAge, config.HistoryMaximumAttempts,
	))
	if err != nil {
		return nil, fmt.Errorf("compose Tron history activation plan: %w", err)
	}
	// A task deadline that cannot outlast an attempt plus the budget for
	// recording its outcome is refused here rather than clamped every cycle.
	taskTimeout, err := config.History.ResolveTaskTimeout(config.HistoryTaskTimeout)
	if err != nil {
		return nil, fmt.Errorf("TRON_HISTORY_TASK_TIMEOUT: %w", err)
	}
	return &chainruntime.History{
		Worker: worker, Activation: activation, TaskTimeout: taskTimeout,
		EnrollmentLimit: config.ExistingWalletEnrollmentLimit,
	}, nil
}

// verifyGenesis refuses a node that is not serving this runtime's network.
// Tron's network identifier IS the last four bytes of its genesis block id, so
// the node proves its own identity in one call with no lookup table to drift.
func verifyGenesis(ctx context.Context, rpc tron.RPC, reference string) error {
	block, err := rpc.GetBlockByNum(ctx, 0)
	if err != nil {
		return fmt.Errorf("read Tron genesis block: %w", err)
	}
	if block == nil || len(block.Blockid) != 32 {
		return fmt.Errorf("%w: node returned a %d byte genesis block id",
			ErrNetworkMismatch, len(block.GetBlockid()))
	}
	if reported := "0x" + hex.EncodeToString(block.Blockid[28:]); reported != reference {
		return fmt.Errorf("%w: node genesis identifies %s, this runtime serves %s",
			ErrNetworkMismatch, reported, reference)
	}
	return nil
}
