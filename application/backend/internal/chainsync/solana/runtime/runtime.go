// Package runtime is Solana's canonical ingestion: the shared runtime in
// chainsync/runtime over a Solana RPC node, plus the bounded history lane,
// composed inside the runtime because its adapter needs the live decoder.
// Positions are slots, one every ~400ms whether or not a block was produced,
// so the lane must consume ~2.5 positions per second just to hold station.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/chainsync/provisioning"
	chainruntime "fiatless/internal/chainsync/runtime"
	"fiatless/internal/chainsync/solana"
	"fiatless/internal/chainsync/solana/runtimeassets"
	"fiatless/internal/historybackfill"
	historysolana "fiatless/internal/historybackfill/solana"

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

	// HistoryMaximumAttempts is the retry budget of one wallet's history job;
	// past it the wallet is marked failed and never becomes sweepable.
	HistoryMaximumAttempts int `env:"SOLANA_HISTORY_MAXIMUM_ATTEMPTS, default=10"`
	// HistoryFloorSlot is the oldest slot whose blocks the RPC must still serve
	// before a wallet may be called synchronized. 0 demands a full archive: a
	// pruning RPC ends a wallet's walk with a short page indistinguishable from
	// no history left. It bounds the block store only; see
	// historybackfill/solana.Adapter.verifyLedgerFloor for the address index.
	HistoryFloorSlot int64 `env:"SOLANA_HISTORY_FLOOR_SLOT, default=0"`
	// HistoryAddressIndexRetentionAttested is the operator's statement that the
	// RPC retains the per-address signature index far enough back to have
	// answered an IMPORTED wallet's whole walk; an allocated wallet carries its
	// own activation floor. Left false, imported wallets are refused. Mainnet
	// refuses it; see New.
	HistoryAddressIndexRetentionAttested bool `env:"SOLANA_HISTORY_ADDRESS_INDEX_RETENTION_ATTESTED, default=false"`
	History                              historybackfill.Config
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
		LivePrefetchDepth:        8,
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

// Network is the single Solana cluster this runtime serves. SPL assets are
// admitted, not provisioned here.
type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// Signer is the custody identity recorded immutably in
	// chain_signer_bindings; nil means deposit-only.
	Signer *provisioning.SignerBinding
	// SweepEnabled makes the native asset eligible for consolidation.
	SweepEnabled bool

	// HistoryDiscovery answers "which slots has this address appeared in" and
	// HistoryBlocks reads those slots, on their own client so the backfill and
	// the live scanner cannot starve each other. A nil discovery composes no
	// history lane, which leaves every wallet 'pending' and therefore never
	// sweepable.
	HistoryDiscovery historysolana.Discovery
	HistoryBlocks    historysolana.BlockSource
}

// Bundle is immutable after construction except for what an allowlist
// adoption swaps: the scanner's decoder and the history lane.
type Bundle = chainruntime.Bundle[solana.Observation]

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
	// The attestation certifies an imported wallet on the operator's say-so,
	// and a wallet wrongly marked 'completed' becomes sweepable while carrying
	// deposits nothing enumerated: on mainnet that is customer money.
	if config.HistoryAddressIndexRetentionAttested && network.Reference == MainnetReference {
		return nil, errors.New(
			"SOLANA_HISTORY_ADDRESS_INDEX_RETENTION_ATTESTED=true is refused on mainnet: " +
				"it certifies an imported wallet's history from the operator's attestation " +
				"instead of a per-wallet floor, and verifyLedgerFloor cannot prove " +
				"getSignaturesForAddress enumerated the whole range -- its own doc comment " +
				"concedes the residual risk is a wallet marked 'completed' whose oldest " +
				"deposits were never indexed, and 'completed' is the status every sweep " +
				"query requires; mainnet Solana history always demands a provable floor, " +
				"see G1 in docs/V1-DEFINITION-OF-DONE.md")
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
			return LoadAssets(ctx, db, network, config)
		},
	}, chainruntime.Network{
		BlockchainID: network.BlockchainID, Reference: network.Reference,
		Signer: network.Signer, SweepEnabled: network.SweepEnabled,
	}, config.shared())
}

// LoadAssets builds the decoder pinned to the activated allowlist revision
// and, when a discovery source is configured, the history lane against the
// same decoder. The bundle runs it at Provision and again at every allowlist
// adoption, so a wallet's backfill decodes a token admitted after startup.
func LoadAssets(
	ctx context.Context, db *gorm.DB, network Network, config Config,
) (chainruntime.Assets[solana.Observation], error) {
	var none chainruntime.Assets[solana.Observation]
	snapshot, err := runtimeassets.Load(ctx, db, network.BlockchainID)
	if err != nil {
		return none, fmt.Errorf("load canonical Solana assets: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return none, fmt.Errorf("compose canonical Solana decoder: %w", err)
	}
	history, err := composeHistory(db, decoder, network, config)
	if err != nil {
		return none, err
	}
	return chainruntime.Assets[solana.Observation]{
		Revision: snapshot.Revision, Decoder: decoder, History: history,
	}, nil
}

// composeHistory builds the bounded history lane; a nil discovery composes
// nothing.
func composeHistory(
	db *gorm.DB, decoder *solana.Decoder, network Network, config Config,
) (*chainruntime.History, error) {
	if network.HistoryDiscovery == nil {
		return nil, nil
	}
	loader, err := historysolana.NewSQLAssetLoader(db)
	if err != nil {
		return nil, fmt.Errorf("compose Solana history asset loader: %w", err)
	}
	adapter, err := historysolana.NewAdapter(
		network.BlockchainID, network.HistoryDiscovery, network.HistoryBlocks, decoder, loader,
		historysolana.Config{
			FloorSlot:                     config.HistoryFloorSlot,
			AddressIndexRetentionAttested: config.HistoryAddressIndexRetentionAttested,
		})
	if err != nil {
		return nil, fmt.Errorf("compose Solana history adapter: %w", err)
	}
	return chainruntime.ComposeHistory(db, "Solana", network.BlockchainID, chainruntime.HistoryLane{
		Adapter: adapter,
		Plan: historysolana.ActivationPlan(
			network.BlockchainID, chainruntime.HistoryCheckpointMaximumAge,
			config.HistoryMaximumAttempts, config.HistoryAddressIndexRetentionAttested),
		Config: config.History,
	})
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
