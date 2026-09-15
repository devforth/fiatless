// Package runtime is Bitcoin's canonical ingestion: the shared runtime in
// chainsync/runtime over Bitcoin Core, plus the startup question no other
// chain asks: can this node serve prevouts?
package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/chainsync/bitcoin/runtimeassets"
	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/provisioning"
	chainruntime "fiatless/internal/chainsync/runtime"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/historybackfill"
	historybitcoin "fiatless/internal/historybackfill/bitcoin"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Bitcoin's CAIP-2 references are the first 32 hex characters of each
// network's genesis block hash (bip122).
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
	// Provider records which kind of node produced a checkpoint.
	Provider = "bitcoin-core"
)

// NodeRPC is the scanner's read methods plus the startup-only capability
// report that proves the node can serve prevouts.
type NodeRPC interface {
	bitcoin.RPC
	bitcoin.ChainInfoRPC
}

// Config is the deployment-owned part of this runtime; the schedule is fixed
// in shared().
type Config struct {
	// Enabled gates the whole runtime; the composition root refuses false.
	Enabled bool `env:"BITCOIN_CANONICAL_ENABLED, default=true"`
	// Owner identifies this replica in the scanner lease.
	Owner string
	// Six is Bitcoin's conventional finality; depth is the only finality it has.
	RequiredConfirmations int64 `env:"BITCOIN_CANONICAL_CONFIRMATIONS, default=6"`
	// MaxReorgDepth must stay BELOW RequiredConfirmations (New enforces it): a
	// confirmed coin is already in the spendable set, possibly reserved, signed
	// or spent, which no rewind can undo.
	MaxReorgDepth uint64 `env:"BITCOIN_CANONICAL_MAX_REORG_DEPTH, default=5"`

	// HistoryMaximumAttempts is the retry budget of one wallet's history job;
	// past it the wallet is marked failed and never becomes sweepable, and on
	// Bitcoin an unswept coin is never spendable by any withdrawal.
	HistoryMaximumAttempts int `env:"BITCOIN_HISTORY_MAXIMUM_ATTEMPTS, default=10"`
	History                historybackfill.Config
}

// shared fixes the schedule around a ten-minute block target; a verbosity-3
// mainnet block is tens of megabytes, so ten drain steps is a catch-up budget.
func (c Config) shared() chainruntime.Config {
	return chainruntime.Config{
		Owner: c.Owner, RequiredConfirmations: c.RequiredConfirmations, MaxReorgDepth: c.MaxReorgDepth,
		ScannerPollInterval: 30 * time.Second, ScannerDrainTimeout: 120 * time.Second,
		ScannerLeaseDuration: 300 * time.Second, ScannerStaleAfter: 10 * time.Minute,
		LiveDrainMaxSteps:        10,
		LivePrefetchDepth:        8,
		ConfirmationPollInterval: 60 * time.Second, ConfirmationTimeout: 120 * time.Second,
		ConfirmationDrainMaxTransactions: 200,
		WatchdogPollInterval:             60 * time.Second, WatchdogTimeout: 30 * time.Second,
	}
}

// Network is the single Bitcoin network this runtime serves. Bitcoin has
// exactly one asset, which the seeder provisions.
type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// Signer is the custody identity recorded immutably in
	// chain_signer_bindings; nil means deposit-only.
	Signer *provisioning.SignerBinding
	// SweepEnabled makes the native asset eligible for consolidation.
	SweepEnabled bool

	// HistoryDiscovery answers "which blocks touched this address" — Core has
	// no address index, so it is an Esplora instance. Their contents are read
	// through this runtime's own node source and decoder, so the index cannot
	// describe a satoshi that reaches the ledger. A nil discovery composes no
	// history lane, and on Bitcoin that means no coin is ever swept into the
	// treasury and no withdrawal can be paid.
	HistoryDiscovery historybitcoin.Discovery
}

// Bundle is immutable after construction except for what an allowlist
// adoption swaps: the scanner's decoder and the history lane.
type Bundle = chainruntime.Bundle[bitcoin.Observation]

var (
	ErrDisabled = chainruntime.ErrDisabled
	// ErrNetworkMismatch means the node serves a different network; signet
	// blocks ingested under a mainnet identity look exactly like real deposits.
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
			return LoadAssets(ctx, db, source, network, config)
		},
		Preflight: core.preflightPrevouts,
	}, chainruntime.Network{
		BlockchainID: network.BlockchainID, Reference: network.Reference,
		Signer: network.Signer, SweepEnabled: network.SweepEnabled,
	}, config.shared())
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

// LoadAssets builds the decoder pinned to the activated allowlist revision and
// the history lane against that same decoder. The bundle runs it at Provision
// and again at every allowlist adoption; Bitcoin admits no tokens, so what this
// keeps in step is the ONE decoder every lane attributes blocks with.
func LoadAssets(
	ctx context.Context, db *gorm.DB, blocks historybitcoin.BlockSource,
	network Network, config Config,
) (chainruntime.Assets[bitcoin.Observation], error) {
	var none chainruntime.Assets[bitcoin.Observation]
	snapshot, err := runtimeassets.Load(ctx, db, network.BlockchainID)
	if err != nil {
		return none, fmt.Errorf("load canonical Bitcoin assets: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return none, fmt.Errorf("compose canonical Bitcoin decoder: %w", err)
	}
	history, err := composeHistory(db, blocks, decoder, network, config)
	if err != nil {
		return none, err
	}
	return chainruntime.Assets[bitcoin.Observation]{
		Revision: snapshot.Revision, Decoder: decoder, History: history,
	}, nil
}

// composeHistory builds the bounded history lane; a nil discovery composes
// nothing. Bitcoin's page writer also tells the UTXO lane it owes outpoints
// below its monotonic cursor, in the same transaction.
func composeHistory(
	db *gorm.DB, blocks historybitcoin.BlockSource, decoder *bitcoin.Decoder,
	network Network, config Config,
) (*chainruntime.History, error) {
	if network.HistoryDiscovery == nil {
		return nil, nil
	}
	adapter, err := historybitcoin.NewAdapter(
		network.BlockchainID, network.HistoryDiscovery, blocks, decoder)
	if err != nil {
		return nil, fmt.Errorf("compose Bitcoin history adapter: %w", err)
	}
	return chainruntime.ComposeHistory(db, "Bitcoin", network.BlockchainID, chainruntime.HistoryLane{
		Adapter: adapter,
		Plan: historybitcoin.ActivationPlan(
			network.BlockchainID, chainruntime.HistoryCheckpointMaximumAge,
			config.HistoryMaximumAttempts),
		Config:     config.History,
		PageWriter: func(w *canonical.Writer) (historybackfill.PageWriter, error) { return historybitcoin.NewPageWriter(w) },
	})
}

// node answers the two startup questions the scanner's Source cannot.
type node struct {
	rpc       NodeRPC
	reference string
}

// verifyGenesis refuses a node whose genesis hash does not start with this
// runtime's CAIP-2 reference.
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

// preflightPrevouts proves the node can serve `getblock ... 3` over the range
// this checkpoint is about to scan, at the one moment the resume position is
// known and no checkpoint has been written.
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
