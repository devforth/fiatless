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

// Tron's published network identifiers (the last four bytes of each genesis
// block id) are this runtime's CAIP-2 references.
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

// Config is the deployment-owned part of this runtime; the schedule is fixed
// in shared().
type Config struct {
	// Enabled gates the whole runtime; the composition root refuses false.
	Enabled bool `env:"TRON_CANONICAL_ENABLED, default=true"`
	// Owner identifies this replica in the scanner lease.
	Owner string
	// Tron's SR consensus solidifies a block after roughly 19 confirmations.
	RequiredConfirmations int64 `env:"TRON_CANONICAL_CONFIRMATIONS, default=25"`
	// A fork deeper than this is an incident, not a reorg.
	MaxReorgDepth uint64 `env:"TRON_CANONICAL_MAX_REORG_DEPTH, default=64"`

	// HistoryMaximumAttempts is the retry budget of one wallet's history job.
	HistoryMaximumAttempts int `env:"TRON_HISTORY_MAXIMUM_ATTEMPTS, default=10"`
	History                historybackfill.Config
}

const (
	// checkpointMaximumAge is how stale the checkpoint a wallet's history is
	// bounded at may be.
	checkpointMaximumAge = 10 * time.Minute
	// existingWalletEnrollmentLimit bounds how many pre-cutover wallets one
	// history cycle enrolls.
	existingWalletEnrollmentLimit = 100
)

// shared fixes the schedule.
func (c Config) shared() chainruntime.Config {
	return chainruntime.Config{
		Owner: c.Owner, RequiredConfirmations: c.RequiredConfirmations, MaxReorgDepth: c.MaxReorgDepth,
		ScannerPollInterval: 3 * time.Second, ScannerDrainTimeout: 60 * time.Second,
		ScannerLeaseDuration: 90 * time.Second, ScannerStaleAfter: 5 * time.Minute,
		LiveDrainMaxSteps:        25,
		ConfirmationPollInterval: 5 * time.Second, ConfirmationTimeout: 60 * time.Second,
		ConfirmationDrainMaxTransactions: 200,
		WatchdogPollInterval:             30 * time.Second, WatchdogTimeout: 30 * time.Second,
	}
}

// Network is the single Tron network this runtime serves. TRC-20 assets are
// admitted, not provisioned here.
type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// Signer is the custody identity recorded immutably in
	// chain_signer_bindings; nil means deposit-only.
	Signer *provisioning.SignerBinding
	// SweepEnabled makes the native asset eligible for consolidation.
	SweepEnabled bool

	// HistoryDiscovery answers "which blocks has this address appeared in".
	// Nil composes no history lane, which leaves every wallet 'pending' and
	// therefore never sweepable.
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
	return bundle, nil
}

// loadAssets builds the decoder pinned to the activated allowlist revision
// and, when a discovery source is configured, the history lane against the
// same decoder.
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

// composeHistory builds the bounded history lane; a nil discovery composes
// nothing.
func composeHistory(
	db *gorm.DB, blocks historytron.BlockSource, decoder *tron.Decoder, network Network, config Config,
) (*chainruntime.History, error) {
	if network.HistoryDiscovery == nil {
		return nil, nil
	}
	// A second stateless canonical writer with the runtime's own address mode.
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
		network.BlockchainID, checkpointMaximumAge, config.HistoryMaximumAttempts,
	))
	if err != nil {
		return nil, fmt.Errorf("compose Tron history activation plan: %w", err)
	}
	taskTimeout, err := config.History.ResolveTaskTimeout(0)
	if err != nil {
		return nil, fmt.Errorf("Tron history task timeout: %w", err)
	}
	return &chainruntime.History{
		Worker: worker, Activation: activation, TaskTimeout: taskTimeout,
		EnrollmentLimit: existingWalletEnrollmentLimit,
	}, nil
}

// verifyGenesis refuses a node whose genesis block id does not end in this
// runtime's network identifier.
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
