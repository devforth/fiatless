// Package runtime is Solana's canonical ingestion: the shared runtime in
// chainsync/runtime over a Solana RPC node. Positions are slots, one every
// ~400ms whether or not a block was produced, so the lane must consume ~2.5
// positions per second just to hold station.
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
// genesis hash (CAIP-30).
const (
	MainnetReference = "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp"
	DevnetReference  = "EtWTRABZaYq6iMfeYKouRu166VU2xqa1"
	TestnetReference = "4uhcVJyU9pJkvQyS88uRDiswHXSCkY3z"

	// Namespace is Solana's CAIP-2 namespace.
	Namespace = "solana"
	// NativeDecimals is SOL's scale: 1 SOL is 1_000_000_000 lamports.
	NativeDecimals = 9

	provider = "solana-rpc"
)

// Config is the deployment-owned part of this runtime; the schedule is fixed
// in shared().
type Config struct {
	// Enabled gates the whole runtime; the composition root refuses false.
	Enabled bool `env:"SOLANA_CANONICAL_ENABLED, default=true"`
	// Owner identifies this replica in the scanner lease.
	Owner string
	// One: the source reads at the `finalized` commitment, and rolling back a
	// rooted slot is a consensus failure no confirmation count survives.
	RequiredConfirmations int64 `env:"SOLANA_CANONICAL_CONFIRMATIONS, default=1"`
	// Small: at finalized any fork is already an incident that needs a human.
	MaxReorgDepth uint64 `env:"SOLANA_CANONICAL_MAX_REORG_DEPTH, default=32"`
}

// shared fixes the schedule. A drain step is one slot at ~150ms, so 25 steps a
// cycle would never work off an outage; 250 makes the drain timeout the
// binding constraint. A slot holds far more transactions than another chain's
// block, hence the larger confirmation budget.
func (c Config) shared() chainruntime.Config {
	return chainruntime.Config{
		Owner: c.Owner, RequiredConfirmations: c.RequiredConfirmations, MaxReorgDepth: c.MaxReorgDepth,
		ScannerPollInterval: time.Second, ScannerDrainTimeout: 45 * time.Second,
		ScannerLeaseDuration: 90 * time.Second, ScannerStaleAfter: 3 * time.Minute,
		LiveDrainMaxSteps:        250,
		ConfirmationPollInterval: 2 * time.Second, ConfirmationTimeout: 60 * time.Second,
		ConfirmationDrainMaxTransactions: 1000,
		WatchdogPollInterval:             30 * time.Second, WatchdogTimeout: 30 * time.Second,
	}
}

// NodeRPC is the scanner's read methods plus getGenesisHash, the startup-only
// question that proves which cluster the node is on.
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
	// ErrNetworkMismatch means the node serves a different cluster; devnet
	// slots ingested under a mainnet identity look exactly like real deposits.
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
	// The zero config reads at `finalized`; commitment is not a knob because
	// RequiredConfirmations=1 is only honest at that commitment.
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

// verifyGenesis refuses a node whose genesis hash does not start with this
// runtime's CAIP-2 reference.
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
