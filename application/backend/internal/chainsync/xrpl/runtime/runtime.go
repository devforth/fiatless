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
	// NativeDecimals is XRP's scale.
	NativeDecimals = runtimeassets.NativeDecimals

	provider = "xrpl-jsonrpc"
)

// RequiredConfirmations and MaxReorgDepth are constants: a validated ledger
// is final the moment it is committed, and a rewind deeper than one ledger
// means a node served a forked history or the wrong network, which halts the
// lane with reorg_depth_exceeded rather than rewriting "final" ledgers.
const (
	RequiredConfirmations = int64(1)
	MaxReorgDepth         = uint64(1)
)

// Config is the deployment-owned part of this runtime; the schedule is fixed
// in shared().
type Config struct {
	// Enabled gates the whole runtime; the composition root refuses false.
	Enabled bool `env:"XRPL_CANONICAL_ENABLED, default=true"`
	// Owner identifies this replica in the scanner lease.
	Owner string
}

// shared fixes the schedule around the ~4 second ledger close interval.
func (c Config) shared() chainruntime.Config {
	return chainruntime.Config{
		Owner: c.Owner, RequiredConfirmations: RequiredConfirmations, MaxReorgDepth: MaxReorgDepth,
		ScannerPollInterval: 4 * time.Second, ScannerDrainTimeout: 60 * time.Second,
		ScannerLeaseDuration: 90 * time.Second, ScannerStaleAfter: 2 * time.Minute,
		LiveDrainMaxSteps:        25,
		ConfirmationPollInterval: 5 * time.Second, ConfirmationTimeout: 60 * time.Second,
		ConfirmationDrainMaxTransactions: 200,
		WatchdogPollInterval:             30 * time.Second, WatchdogTimeout: 30 * time.Second,
	}
}

type (
	// Network is the single XRPL network this runtime serves. Issued
	// currencies are admitted, not provisioned here.
	Network = chainruntime.Network
	Bundle  = chainruntime.Bundle[chainxrpl.Observation]
)

var (
	ErrDisabled = chainruntime.ErrDisabled
	// ErrNetworkMismatch means the node is not serving this runtime's network.
	ErrNetworkMismatch = errors.New("XRPL node serves a different network")
)

// New composes the runtime. It returns (nil, nil) when the runtime is
// disabled. The XRPL Source speaks JSON-RPC itself, so node is its config
// rather than an adapter interface.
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

// loadAssets builds the decoder from the same loader the history adapter uses.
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

// verifyNetwork refuses a node whose server_info network_id is not this
// runtime's reference; a node that cannot name its network is refused rather
// than assumed (see chainxrpl.ErrNetworkIDUnavailable).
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
