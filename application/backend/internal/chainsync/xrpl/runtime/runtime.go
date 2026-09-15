// Package runtime is XRPL's canonical ingestion: the shared runtime in
// chainsync/runtime over a rippled JSON-RPC node, plus the bounded history
// lane, composed inside the runtime because its adapter needs the live
// decoder.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"fiatless/internal/chainsync/provisioning"
	chainruntime "fiatless/internal/chainsync/runtime"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/chainsync/xrpl/runtimeassets"
	"fiatless/internal/historybackfill"
	historyxrpl "fiatless/internal/historybackfill/xrpl"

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

	// HistoryMaximumAttempts is the retry budget of one wallet's history job;
	// past it the wallet is marked failed and never becomes sweepable.
	HistoryMaximumAttempts int `env:"XRPL_HISTORY_MAXIMUM_ATTEMPTS, default=10"`
	// HistoryFloorLedger is the oldest ledger this deployment claims its node
	// can serve. account_tx answers with the range it actually searched, and
	// the adapter refuses to call a wallet synchronized when that range starts
	// above this floor. Zero takes the network default; see floorLedger.
	HistoryFloorLedger int64 `env:"XRPL_HISTORY_FLOOR_LEDGER"`
	History            historybackfill.Config
}

// shared fixes the schedule around the ~4 second ledger close interval.
func (c Config) shared() chainruntime.Config {
	return chainruntime.Config{
		Owner: c.Owner, RequiredConfirmations: RequiredConfirmations, MaxReorgDepth: MaxReorgDepth,
		ScannerPollInterval: 4 * time.Second, ScannerDrainTimeout: 60 * time.Second,
		ScannerLeaseDuration: 90 * time.Second, ScannerStaleAfter: 2 * time.Minute,
		LiveDrainMaxSteps:        25,
		LivePrefetchDepth:        8,
		ConfirmationPollInterval: 5 * time.Second, ConfirmationTimeout: 60 * time.Second,
		ConfirmationDrainMaxTransactions: 200,
		WatchdogPollInterval:             30 * time.Second, WatchdogTimeout: 30 * time.Second,
	}
}

// Network is the single XRPL network this runtime serves. Issued currencies
// are admitted, not provisioned here.
type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// Signer is the custody identity recorded immutably in
	// chain_signer_bindings; nil means deposit-only.
	Signer *provisioning.SignerBinding
	// SweepEnabled makes the native asset eligible for consolidation.
	SweepEnabled bool

	// HistoryDiscovery answers "which ledgers has this account appeared in"
	// and HistoryLedgers reads those ledgers, on their own transport so the
	// backfill and the live scanner cannot starve each other. A nil discovery
	// composes no history lane, which leaves every wallet 'pending' and
	// therefore never sweepable.
	HistoryDiscovery historyxrpl.Discovery
	HistoryLedgers   historyxrpl.LedgerSource
}

// Bundle is immutable after construction except for what an allowlist
// adoption swaps: the scanner's decoder and the history lane.
type Bundle = chainruntime.Bundle[chainxrpl.Observation]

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
			return LoadAssets(ctx, db, network, config)
		},
	}, chainruntime.Network{
		BlockchainID: network.BlockchainID, Reference: network.Reference,
		Signer: network.Signer, SweepEnabled: network.SweepEnabled,
	}, config.shared())
}

// LoadAssets builds the decoder pinned to the activated allowlist revision
// and, when a discovery source is configured, the history lane against that
// same decoder. The bundle runs it at Provision and again at every allowlist
// adoption, so a wallet's backfill decodes a currency admitted after startup.
func LoadAssets(
	ctx context.Context, db *gorm.DB, network Network, config Config,
) (chainruntime.Assets[chainxrpl.Observation], error) {
	var none chainruntime.Assets[chainxrpl.Observation]
	snapshot, err := runtimeassets.Load(ctx, db, network.BlockchainID)
	if err != nil {
		return none, fmt.Errorf("load canonical XRPL assets: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return none, fmt.Errorf("compose canonical XRPL decoder: %w", err)
	}
	history, err := composeHistory(db, decoder, network, config)
	if err != nil {
		return none, err
	}
	return chainruntime.Assets[chainxrpl.Observation]{
		Revision: snapshot.Revision, Decoder: decoder, History: history,
	}, nil
}

// composeHistory builds the bounded history lane; a nil discovery composes
// nothing, which leaves every wallet at history_sync_status='pending'.
func composeHistory(
	db *gorm.DB, decoder *chainxrpl.Decoder, network Network, config Config,
) (*chainruntime.History, error) {
	if network.HistoryDiscovery == nil {
		return nil, nil
	}
	adapter, err := historyxrpl.NewAdapter(
		network.BlockchainID, network.HistoryDiscovery, network.HistoryLedgers, decoder,
		historyxrpl.Config{FloorLedger: config.floorLedger(network.Reference)})
	if err != nil {
		return nil, fmt.Errorf("compose XRPL history adapter: %w", err)
	}
	return chainruntime.ComposeHistory(db, "XRPL", network.BlockchainID, chainruntime.HistoryLane{
		Adapter: adapter,
		Plan: historyxrpl.ActivationPlan(
			network.BlockchainID, chainruntime.HistoryCheckpointMaximumAge,
			config.HistoryMaximumAttempts),
		Config: config.History,
	})
}

// floorLedger is the oldest ledger this deployment claims its node can serve.
// Unset, it is the network's own default — keyed on the reference, because
// the reference is what says which ledger history exists.
func (c Config) floorLedger(reference string) int64 {
	if c.HistoryFloorLedger > 0 {
		return c.HistoryFloorLedger
	}
	if reference == MainnetReference {
		return historyxrpl.MainnetFloorLedger
	}
	return historyxrpl.DefaultFloorLedger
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
