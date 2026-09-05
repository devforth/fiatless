// Package runtime is XRPL's canonical ingestion: the shared runtime in
// chainsync/runtime over a rippled JSON-RPC node.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	chainruntime "fiatless/internal/chainsync/runtime"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/chainsync/xrpl/runtimeassets"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The XRP Ledger's CAIP-2 references are ordinals rather than chain IDs or
// genesis hashes.
const (
	MainnetReference = "0"
	TestnetReference = "1"
	DevnetReference  = "2"

	// Namespace is XRPL's CAIP-2 namespace.
	Namespace = "xrpl"
	// NativeDecimals is XRP's scale, defined once next to the decoder's own
	// fixed drops scale so the two cannot drift apart.
	NativeDecimals = runtimeassets.NativeDecimals

	provider = "xrpl-jsonrpc"
)

// RequiredConfirmations and MaxReorgDepth are constants rather than knobs
// because on XRPL neither is a tuning decision. A validated ledger is final
// the moment it is committed: one confirmation is exactly that, and more would
// only delay every deposit by multiples of four seconds. MaxReorgDepth is a
// tripwire, not a window: a validated ledger cannot be replaced, so the scanner
// reaching its reorg path at all means a node served a forked history or the
// wrong network. 1 is the floor scan.Config accepts, so anything divergent
// beyond a single ledger halts the lane with reorg_depth_exceeded — and,
// through migration 31, stops admitting withdrawals — instead of quietly
// rewriting "final" ledgers.
const (
	RequiredConfirmations = int64(1)
	MaxReorgDepth         = uint64(1)
)

// Config is every knob this runtime exposes. Zero values take the defaults
// below; the relationships between them are validated at construction so a
// misconfigured deployment fails at startup rather than mid-ledger.
type Config struct {
	// Enabled gates the whole runtime. Default ON: the composition root
	// refuses a deployment that turns it off (see requireCanonical).
	Enabled bool   `env:"XRPL_CANONICAL_ENABLED, default=true"`
	Owner   string `env:"XRPL_CANONICAL_OWNER"`

	// ScannerPollInterval tracks the ~4 second ledger close interval. Polling
	// faster only burns the node's rate limit on ledgers that have not closed.
	ScannerPollInterval  time.Duration `env:"XRPL_SCANNER_POLL_INTERVAL, default=4s"`
	ScannerDrainTimeout  time.Duration `env:"XRPL_SCANNER_DRAIN_TIMEOUT, default=60s"`
	ScannerLeaseDuration time.Duration `env:"XRPL_SCANNER_LEASE_DURATION, default=90s"`
	// Roughly thirty missed ledgers: squarely "this node stopped answering".
	ScannerStaleAfter time.Duration `env:"XRPL_SCANNER_STALE_AFTER, default=2m"`
	LiveDrainMaxSteps int           `env:"XRPL_LIVE_DRAIN_MAX_STEPS, default=25"`

	ConfirmationPollInterval         time.Duration `env:"XRPL_CONFIRMATION_POLL_INTERVAL, default=5s"`
	ConfirmationTimeout              time.Duration `env:"XRPL_CONFIRMATION_TIMEOUT, default=60s"`
	ConfirmationDrainMaxTransactions int           `env:"XRPL_CONFIRMATION_DRAIN_MAX_TRANSACTIONS, default=200"`

	WatchdogPollInterval time.Duration `env:"XRPL_WATCHDOG_POLL_INTERVAL, default=30s"`
	WatchdogTimeout      time.Duration `env:"XRPL_WATCHDOG_TIMEOUT, default=30s"`
}

func (c Config) shared() chainruntime.Config {
	return chainruntime.Config{
		Owner: c.Owner, RequiredConfirmations: RequiredConfirmations, MaxReorgDepth: MaxReorgDepth,
		ScannerPollInterval: c.ScannerPollInterval, ScannerDrainTimeout: c.ScannerDrainTimeout,
		ScannerLeaseDuration: c.ScannerLeaseDuration, ScannerStaleAfter: c.ScannerStaleAfter,
		LiveDrainMaxSteps:        c.LiveDrainMaxSteps,
		ConfirmationPollInterval: c.ConfirmationPollInterval, ConfirmationTimeout: c.ConfirmationTimeout,
		ConfirmationDrainMaxTransactions: c.ConfirmationDrainMaxTransactions,
		WatchdogPollInterval:             c.WatchdogPollInterval, WatchdogTimeout: c.WatchdogTimeout,
	}
}

type (
	// Network is the single XRPL network this runtime serves. Issued
	// currencies are ADMITTED against an operator-approved issuer, and the
	// runtime picks them up from the activated allowlist revision; one the
	// decoder cannot key fails startup loudly rather than ingesting ledgers
	// with an asset's movements missing.
	Network = chainruntime.Network
	Bundle  = chainruntime.Bundle[chainxrpl.Observation]
)

var (
	ErrDisabled = chainruntime.ErrDisabled
	// ErrNetworkMismatch means the node is not serving this runtime's network.
	ErrNetworkMismatch = errors.New("XRPL node serves a different network")
)

// New composes the runtime. It returns (nil, nil) when the runtime is disabled.
//
// node carries the rippled JSON-RPC endpoint and the deployment's rate-limited
// HTTP client: the XRPL Source speaks JSON-RPC itself, so unlike the other
// chains there is no node adapter interface in between.
func New(
	db *gorm.DB, node chainxrpl.SourceConfig, network Network, config Config,
) (*Bundle, error) {
	if !config.Enabled {
		return nil, nil
	}
	if db == nil {
		return nil, errors.New("canonical XRPL runtime requires a database")
	}
	source, err := chainxrpl.NewSource(node)
	if err != nil {
		return nil, fmt.Errorf("compose XRPL source: %w", err)
	}
	return chainruntime.New(db, chainruntime.Spec[chainxrpl.Observation]{
		Name: "xrpl", Label: "XRPL", Namespace: Namespace,
		References:     []string{MainnetReference, TestnetReference, DevnetReference},
		NativeDecimals: NativeDecimals, Stream: chainxrpl.Stream, Provider: provider,
		Source: source,
		VerifyIdentity: func(ctx context.Context) error {
			return verifyNetwork(ctx, source, network.Reference)
		},
		LoadAssets: func(ctx context.Context) (chainruntime.Assets[chainxrpl.Observation], error) {
			return loadAssets(ctx, db, network.BlockchainID)
		},
	}, network, config.shared())
}

// loadAssets builds the decoder from the SAME loader and the same Decoder()
// the bounded-history adapter uses, so live ingestion and backfill parse
// identically by construction.
func loadAssets(
	ctx context.Context, db *gorm.DB, blockchainID uuid.UUID,
) (chainruntime.Assets[chainxrpl.Observation], error) {
	var none chainruntime.Assets[chainxrpl.Observation]
	snapshot, err := runtimeassets.Load(ctx, db, blockchainID)
	if err != nil {
		return none, fmt.Errorf("load canonical XRPL assets: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return none, fmt.Errorf("compose canonical XRPL decoder: %w", err)
	}
	return chainruntime.Assets[chainxrpl.Observation]{Revision: snapshot.Revision, Decoder: decoder}, nil
}

// verifyNetwork refuses a node that is not serving this runtime's network.
// Genesis cannot answer this on XRPL — mainnet's history below ledger 32570
// was lost — so server_info's network_id is the only signal, and it reports
// exactly the ordinals this package uses as references. A node that cannot
// name its network is refused rather than assumed: see
// chainxrpl.ErrNetworkIDUnavailable for why silence would otherwise read as
// Mainnet.
func verifyNetwork(ctx context.Context, source *chainxrpl.Source, reference string) error {
	id, err := source.NetworkID(ctx)
	if err != nil {
		return fmt.Errorf("verify XRPL node network: %w", err)
	}
	if reported := strconv.FormatUint(uint64(id), 10); reported != reference {
		return fmt.Errorf("%w: node reports network %s, this runtime serves %s",
			ErrNetworkMismatch, reported, reference)
	}
	return nil
}
