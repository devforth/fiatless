// Package runtime is Bitcoin's canonical ingestion: the shared runtime in
// chainsync/runtime over Bitcoin Core, plus the one startup question no other
// chain has to ask — can this node serve prevouts?
package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/chainsync/bitcoin/runtimeassets"
	chainruntime "fiatless/internal/chainsync/runtime"
	"fiatless/internal/chainsync/scan"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Bitcoin's CAIP-2 references are the first 32 hex characters of each network's
// genesis block hash (CAIP-2 bip122): a full hash exceeds the 32-character
// reference limit that both the spec and the database CHECK enforce.
const (
	MainnetReference  = "000000000019d6689c085ae165831e93"
	Testnet3Reference = "000000000933ea01ad0ee984209779ba"
	Testnet4Reference = "00000000da84f2bafbbc53dee25a72ae"
	SignetReference   = "00000008819873e925422c1ff0f99f7c"
	RegtestReference  = "0f9188f13cb7b2c71f2a335e3a4fc328"

	// Namespace is Bitcoin's CAIP-2 namespace.
	Namespace = "bip122"
	// NativeDecimals is BTC's scale: 1 BTC is 10^8 satoshis.
	NativeDecimals = 8
	// Provider records which kind of node produced a checkpoint. Only Bitcoin
	// Core can: verbosity 3 is what resolves an input's prevout.
	Provider = "bitcoin-core"
)

// NodeRPC is everything this runtime needs from a Bitcoin node: the scanner's
// read methods plus the startup-only capability report that proves the node
// can serve prevouts. An unproven node mis-ingests silently.
type NodeRPC interface {
	bitcoin.RPC
	bitcoin.ChainInfoRPC
}

// Config is every knob this runtime exposes. Zero values take the defaults
// below; the relationships between them are validated at construction so a
// misconfigured deployment fails at startup rather than mid-block.
type Config struct {
	// Enabled gates the whole runtime. Default ON: the composition root
	// refuses a deployment that turns it off (see requireCanonical).
	Enabled bool   `env:"BITCOIN_CANONICAL_ENABLED, default=true"`
	Owner   string `env:"BITCOIN_CANONICAL_OWNER"`
	// Six is Bitcoin's conventional finality and the near-universal exchange
	// deposit rule. Bitcoin has no solidity tag, so depth is the only finality.
	RequiredConfirmations int64 `env:"BITCOIN_CANONICAL_CONFIRMATIONS, default=6"`
	// MaxReorgDepth must stay BELOW RequiredConfirmations, which New enforces:
	// a rewind of d blocks reverses one that had d confirmations, and on
	// Bitcoin a confirmed coin is already in the spendable set — possibly
	// reserved, signed or spent — which no rewind can undo. Five is the deepest
	// quiet self-repair under the default six; the deepest post-2013 mainnet
	// reorg was four blocks.
	MaxReorgDepth uint64 `env:"BITCOIN_CANONICAL_MAX_REORG_DEPTH, default=5"`

	// A ten-minute block target makes a three-second poll two hundred wasted
	// round trips per block.
	ScannerPollInterval  time.Duration `env:"BITCOIN_SCANNER_POLL_INTERVAL, default=30s"`
	ScannerDrainTimeout  time.Duration `env:"BITCOIN_SCANNER_DRAIN_TIMEOUT, default=120s"`
	ScannerLeaseDuration time.Duration `env:"BITCOIN_SCANNER_LEASE_DURATION, default=300s"`
	ScannerStaleAfter    time.Duration `env:"BITCOIN_SCANNER_STALE_AFTER, default=10m"`
	// A verbosity-3 mainnet block is tens of megabytes, so ten steps is a
	// catch-up budget, not a steady-state one.
	LiveDrainMaxSteps int `env:"BITCOIN_LIVE_DRAIN_MAX_STEPS, default=10"`

	// Confirmations only advance when a block does, so polling faster than
	// the block target buys nothing.
	ConfirmationPollInterval         time.Duration `env:"BITCOIN_CONFIRMATION_POLL_INTERVAL, default=60s"`
	ConfirmationTimeout              time.Duration `env:"BITCOIN_CONFIRMATION_TIMEOUT, default=120s"`
	ConfirmationDrainMaxTransactions int           `env:"BITCOIN_CONFIRMATION_DRAIN_MAX_TRANSACTIONS, default=200"`

	WatchdogPollInterval time.Duration `env:"BITCOIN_WATCHDOG_POLL_INTERVAL, default=60s"`
	WatchdogTimeout      time.Duration `env:"BITCOIN_WATCHDOG_TIMEOUT, default=30s"`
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

type (
	// Network is the single Bitcoin network this runtime serves. Bitcoin has
	// exactly one asset, which the seeder provisions.
	Network = chainruntime.Network
	Bundle  = chainruntime.Bundle[bitcoin.Observation]
)

var (
	ErrDisabled = chainruntime.ErrDisabled
	// ErrNetworkMismatch means the node serves a different Bitcoin network than
	// this runtime is configured for. Nothing downstream can detect that:
	// signet blocks ingested under a mainnet identity produce deposits that
	// look exactly like real ones.
	ErrNetworkMismatch = errors.New("Bitcoin node serves a different network")
)

// New composes the runtime. It returns (nil, nil) when the runtime is disabled.
func New(db *gorm.DB, rpc NodeRPC, network Network, config Config) (*Bundle, error) {
	if !config.Enabled {
		return nil, nil
	}
	if db == nil || rpc == nil {
		return nil, errors.New("canonical Bitcoin runtime requires a database and a node RPC")
	}
	source, err := bitcoin.NewRPCSource(rpc, bitcoin.RPCSourceConfig{})
	if err != nil {
		return nil, fmt.Errorf("compose Bitcoin source: %w", err)
	}
	core := node{rpc: rpc, reference: network.Reference}
	bundle, err := chainruntime.New(db, chainruntime.Spec[bitcoin.Observation]{
		Name: "bitcoin", Label: "Bitcoin", Namespace: Namespace,
		References: []string{
			MainnetReference, Testnet3Reference, Testnet4Reference, SignetReference, RegtestReference,
		},
		NativeDecimals: NativeDecimals, Stream: bitcoin.Stream, Provider: Provider,
		Source:         source,
		VerifyIdentity: core.verifyGenesis,
		LoadAssets: func(ctx context.Context) (chainruntime.Assets[bitcoin.Observation], error) {
			return loadAssets(ctx, db, network.BlockchainID)
		},
		Preflight: core.preflightPrevouts,
	}, network, config.shared())
	if err != nil {
		return nil, err
	}
	if config.MaxReorgDepth >= uint64(config.RequiredConfirmations) {
		return nil, fmt.Errorf(
			"BITCOIN_CANONICAL_MAX_REORG_DEPTH %d must be below BITCOIN_CANONICAL_CONFIRMATIONS %d",
			config.MaxReorgDepth, config.RequiredConfirmations)
	}
	return bundle, nil
}

func loadAssets(
	ctx context.Context, db *gorm.DB, blockchainID uuid.UUID,
) (chainruntime.Assets[bitcoin.Observation], error) {
	var none chainruntime.Assets[bitcoin.Observation]
	snapshot, err := runtimeassets.Load(ctx, db, blockchainID)
	if err != nil {
		return none, fmt.Errorf("load canonical Bitcoin assets: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return none, fmt.Errorf("compose canonical Bitcoin decoder: %w", err)
	}
	return chainruntime.Assets[bitcoin.Observation]{Revision: snapshot.Revision, Decoder: decoder}, nil
}

// node answers the two startup questions the scanner's Source cannot: it only
// ever reads forward from a cursor.
type node struct {
	rpc       NodeRPC
	reference string
}

// verifyGenesis refuses a node that is not serving this runtime's network.
// The CAIP-2 reference IS the truncated genesis hash, so the node proves its
// own identity in one call with no lookup table to drift.
func (n node) verifyGenesis(ctx context.Context) error {
	hash, err := n.rpc.BlockHash(ctx, 0)
	if err != nil {
		return fmt.Errorf("read Bitcoin genesis hash: %w", err)
	}
	hash = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(hash), "0x"))
	if len(hash) != 64 || !strings.HasPrefix(hash, n.reference) {
		return fmt.Errorf("%w: node genesis %q is not %q", ErrNetworkMismatch, hash, n.reference)
	}
	return nil
}

// preflightPrevouts proves the node can serve `getblock … 3` over the range
// this checkpoint is about to scan. Core omits prevout rather than reporting
// that it cannot produce one, so a pre-25.0 or over-pruned node would
// otherwise be discovered only after it had silently dropped every debit in a
// block. It runs as the provisioning gate because that is the one moment the
// exact resume position is known and no checkpoint has been written.
func (n node) preflightPrevouts(ctx context.Context, boundaries []scan.ProvisionBoundary) error {
	for _, boundary := range boundaries {
		if boundary.Position < 0 {
			return fmt.Errorf("canonical Bitcoin boundary position %d is negative", boundary.Position)
		}
		if err := bitcoin.PreflightPrevouts(ctx, n.rpc, uint64(boundary.Position)); err != nil {
			return err
		}
	}
	return nil
}
