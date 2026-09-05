// Package runtime is Solana's canonical ingestion: the shared runtime in
// chainsync/runtime over a Solana RPC node.
//
// The scanner timings are nothing like the other chains' because Solana
// positions are SLOTS: one arrives every ~400ms whether or not its leader
// produced anything, so this lane must consume ~2.5 positions per second just
// to hold station, and one delivery per position is the shared scanner's
// contract.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	chainruntime "fiatless/internal/chainsync/runtime"
	"fiatless/internal/chainsync/solana"
	"fiatless/internal/chainsync/solana/runtimeassets"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Solana's CAIP-2 references are the first 32 characters of each cluster's
// genesis hash (CAIP-30), truncated to the 32-character reference limit the
// provisioning seeder's database CHECK mirrors.
const (
	MainnetReference = "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp"
	DevnetReference  = "EtWTRABZaYq6iMfeYKouRu166VU2xqa1"
	TestnetReference = "4uhcVJyU9pJkvQyS88uRDiswHXSCkY3z"

	// Namespace is Solana's CAIP-2 namespace.
	Namespace = "solana"
	// NativeDecimals is SOL's scale: 1 SOL is 1_000_000_000 lamports. The
	// decoder pins the same constant and refuses any other value, so a
	// misprovisioned network fails at startup instead of crediting 1000x.
	NativeDecimals = 9

	provider = "solana-rpc"
)

// Config is every knob this runtime exposes. Zero values take the defaults
// below; the relationships between them are validated at construction so a
// misconfigured deployment fails at startup rather than mid-slot.
type Config struct {
	// Enabled gates the whole runtime. Default ON: the composition root
	// refuses a deployment that turns it off (see requireCanonical).
	Enabled bool   `env:"SOLANA_CANONICAL_ENABLED, default=true"`
	Owner   string `env:"SOLANA_CANONICAL_OWNER"`
	// One is the honest value. The source reads at the `finalized` commitment,
	// and rolling back a rooted slot is a consensus failure no confirmation
	// count survives, so N more slots would buy no safety and cost ~400ms
	// each. One means "the scanner has durably processed the transaction's
	// own slot".
	RequiredConfirmations int64 `env:"SOLANA_CANONICAL_CONFIRMATIONS, default=1"`
	// Reading at finalized, any fork at all is already an incident, so this
	// is small on purpose: a deep rewind would be reversing money the cluster
	// said was rooted, which needs a human.
	MaxReorgDepth uint64 `env:"SOLANA_CANONICAL_MAX_REORG_DEPTH, default=32"`

	// ScannerPollInterval is the delay between drains, not between slots: a
	// drain consumes a whole backlog per invocation.
	ScannerPollInterval  time.Duration `env:"SOLANA_SCANNER_POLL_INTERVAL, default=1s"`
	ScannerDrainTimeout  time.Duration `env:"SOLANA_SCANNER_DRAIN_TIMEOUT, default=45s"`
	ScannerLeaseDuration time.Duration `env:"SOLANA_SCANNER_LEASE_DURATION, default=90s"`
	ScannerStaleAfter    time.Duration `env:"SOLANA_SCANNER_STALE_AFTER, default=3m"`
	// Each step is one slot at ~150ms against a real provider. At 25 steps a
	// cycle the lane would run under twice real time and never work off an
	// outage; 250 makes the drain timeout the binding constraint instead.
	LiveDrainMaxSteps int `env:"SOLANA_LIVE_DRAIN_MAX_STEPS, default=250"`

	ConfirmationPollInterval time.Duration `env:"SOLANA_CONFIRMATION_POLL_INTERVAL, default=2s"`
	ConfirmationTimeout      time.Duration `env:"SOLANA_CONFIRMATION_TIMEOUT, default=60s"`
	// Solana packs far more transactions into a slot than any other chain
	// here, so this budget is correspondingly larger.
	ConfirmationDrainMaxTransactions int `env:"SOLANA_CONFIRMATION_DRAIN_MAX_TRANSACTIONS, default=1000"`

	WatchdogPollInterval time.Duration `env:"SOLANA_WATCHDOG_POLL_INTERVAL, default=30s"`
	WatchdogTimeout      time.Duration `env:"SOLANA_WATCHDOG_TIMEOUT, default=30s"`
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

// NodeRPC is the scanner's read methods plus the one startup-only question the
// scanner never asks. getGenesisHash is deliberately NOT on solana.RPC, so the
// Source's fakes need not implement it; requiring the pair here is compile-time
// proof that no bundle can exist without the ability to prove which cluster
// its node is on.
type NodeRPC interface {
	solana.RPC
	GetGenesisHash(ctx context.Context) (solanago.Hash, error)
}

type (
	// Network is the single Solana cluster this runtime serves. SPL assets
	// are admitted, not provisioned here.
	Network = chainruntime.Network
	Bundle  = chainruntime.Bundle[solana.Observation]
)

var (
	ErrDisabled = chainruntime.ErrDisabled
	// ErrNetworkMismatch means the node serves a different Solana cluster than
	// this runtime is configured for. Nothing downstream can detect that:
	// devnet slots ingested under a mainnet identity produce deposits that
	// look exactly like real ones.
	ErrNetworkMismatch = errors.New("Solana node serves a different cluster")
)

// New composes the runtime. It returns (nil, nil) when the runtime is disabled.
func New(db *gorm.DB, rpc NodeRPC, network Network, config Config) (*Bundle, error) {
	if !config.Enabled {
		return nil, nil
	}
	if db == nil || rpc == nil {
		return nil, errors.New("canonical Solana runtime requires a database and a node RPC")
	}
	// The zero config leaves the source at the `finalized` commitment.
	// Commitment is not a knob because lowering it to `confirmed` would
	// silently weaken every deposit while the policy above still said one
	// confirmation was enough.
	source, err := solana.NewRPCSource(rpc, solana.RPCSourceConfig{})
	if err != nil {
		return nil, fmt.Errorf("compose Solana source: %w", err)
	}
	return chainruntime.New(db, chainruntime.Spec[solana.Observation]{
		Name: "solana", Label: "Solana", Namespace: Namespace,
		References:     []string{MainnetReference, DevnetReference, TestnetReference},
		NativeDecimals: NativeDecimals, Stream: solana.Stream, Provider: provider,
		Source: source,
		VerifyIdentity: func(ctx context.Context) error {
			return verifyGenesis(ctx, rpc, network.Reference)
		},
		LoadAssets: func(ctx context.Context) (chainruntime.Assets[solana.Observation], error) {
			return loadAssets(ctx, db, network.BlockchainID)
		},
	}, network, config.shared())
}

func loadAssets(
	ctx context.Context, db *gorm.DB, blockchainID uuid.UUID,
) (chainruntime.Assets[solana.Observation], error) {
	var none chainruntime.Assets[solana.Observation]
	snapshot, err := runtimeassets.Load(ctx, db, blockchainID)
	if err != nil {
		return none, fmt.Errorf("load canonical Solana assets: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return none, fmt.Errorf("compose canonical Solana decoder: %w", err)
	}
	return chainruntime.Assets[solana.Observation]{Revision: snapshot.Revision, Decoder: decoder}, nil
}

// verifyGenesis refuses a node that is not serving this runtime's cluster. The
// CAIP-2 reference IS the first 32 characters of the base58 genesis hash, so
// the node proves its own identity in one call with no lookup table to drift.
func verifyGenesis(ctx context.Context, rpc NodeRPC, reference string) error {
	hash, err := rpc.GetGenesisHash(ctx)
	if err != nil {
		return fmt.Errorf("read Solana genesis hash: %w", err)
	}
	if !strings.HasPrefix(hash.String(), reference) {
		return fmt.Errorf("%w: node genesis %s, this runtime serves %s",
			ErrNetworkMismatch, hash, reference)
	}
	return nil
}
