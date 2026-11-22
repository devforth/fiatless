package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/chainsync/provisioning"
	chainruntime "fiatless/internal/chainsync/runtime"
	"fiatless/internal/chainsync/scan"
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

	Namespace      = "solana"
	NativeDecimals = 9

	provider = "solana-rpc"

	// The rewind solana_signed_send_is_provably_absent waits out past a blockhash's expiry (migration 146).
	MaxReorgDepthCeiling = 32
)

type Config struct {
	// The composition root refuses false.
	Enabled bool `env:"SOLANA_CANONICAL_ENABLED, default=true"`
	Owner   string
	// Eight, about 3 s: the spend gate admits a payout while the scanner is fewer behind, and at one it had to sit
	// at the head. Seeded once, so an installed network keeps its policy until the console's policy door moves it.
	RequiredConfirmations int64 `env:"SOLANA_CANONICAL_CONFIRMATIONS, default=8"`
	// Small: at finalized any fork is already an incident that needs a human. At most MaxReorgDepthCeiling.
	MaxReorgDepth uint64 `env:"SOLANA_CANONICAL_MAX_REORG_DEPTH, default=32"`
	// docs/runbooks/halted-chain-recovery.md: "<signature>@<block hash>" entries an operator proved harmless.
	PassUnreadable string `env:"SOLANA_CANONICAL_PASS_UNREADABLE"`

	// Past it the wallet is marked failed and never becomes sweepable.
	HistoryMaximumAttempts int `env:"SOLANA_HISTORY_MAXIMUM_ATTEMPTS, default=10"`
	// 0 demands a full archive: a pruning RPC's short page looks exactly like no history left.
	HistoryFloorSlot int64 `env:"SOLANA_HISTORY_FLOOR_SLOT, default=0"`
	// The operator attests the RPC's address index covers imported wallets; false refuses them.
	HistoryAddressIndexRetentionAttested bool `env:"SOLANA_HISTORY_ADDRESS_INDEX_RETENTION_ATTESTED, default=false"`
	History                              historybackfill.Config
}

// 250 steps, not 25: a step is one ~150ms slot, and 25 would never work off an outage.
func (c Config) shared() chainruntime.Config {
	return chainruntime.Config{
		Owner: c.Owner, RequiredConfirmations: c.RequiredConfirmations, MaxReorgDepth: c.MaxReorgDepth,
		ConfirmationsSetting: "SOLANA_CANONICAL_CONFIRMATIONS", MaxReorgDepthSetting: "SOLANA_CANONICAL_MAX_REORG_DEPTH",
		ScannerPollInterval: time.Second, ScannerDrainTimeout: 45 * time.Second,
		ScannerLeaseDuration: 90 * time.Second, ScannerStaleAfter: 3 * time.Minute,
		LiveDrainMaxSteps: 250,
		LivePrefetchDepth: 8,
		// A head read before every block caps the scanner below devnet's 4.2 slots a second.
		LiveHeadsReuse:           scan.MaximumHeadsReuse,
		ConfirmationPollInterval: 2 * time.Second, ConfirmationTimeout: 60 * time.Second,
		ConfirmationDrainMaxTransactions: 1000,
		WatchdogPollInterval:             30 * time.Second, WatchdogTimeout: 30 * time.Second,
	}
}

type NodeRPC interface {
	solana.RPC
	GetGenesisHash(ctx context.Context) (solanago.Hash, error)
}

type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// nil means deposit-only.
	Signer *provisioning.SignerBinding

	// Own client, so backfill and the live scanner cannot starve each other.
	// nil composes no history lane: every wallet stays 'pending' and is never swept.
	HistoryDiscovery historysolana.Discovery
	HistoryBlocks    historysolana.BlockSource
}

type Bundle = chainruntime.Bundle[solana.Observation]

var (
	ErrDisabled        = chainruntime.ErrDisabled
	ErrNetworkMismatch = errors.New("Solana node serves a different cluster")
)

// New returns (nil, nil) when the runtime is disabled.
func New(db *gorm.DB, rpc NodeRPC, network Network, config Config) (*Bundle, error) {
	if !config.Enabled {
		return nil, nil
	}
	if db == nil || rpc == nil {
		return nil, errors.New("canonical Solana runtime requires a database and a node RPC")
	}
	// The setting's name, never its value: a value pasted into the wrong setting may be a secret.
	if config.MaxReorgDepth > MaxReorgDepthCeiling {
		return nil, fmt.Errorf("SOLANA_CANONICAL_MAX_REORG_DEPTH is above %d, the rewind a payout's absence proof "+
			"waits out past its blockhash's expiry, so a deeper rewind could replace the block a failed payout rested "+
			"on; set it at or below %d and recreate the api (at finalized a deeper fork halts the scanner for an "+
			"operator)", MaxReorgDepthCeiling, MaxReorgDepthCeiling)
	}
	// Refused on mainnet: a wrongly 'completed' wallet becomes sweepable with unenumerated deposits.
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
	passUnreadable, err := solana.ParsePassUnreadable(config.PassUnreadable)
	if err != nil {
		return nil, fmt.Errorf("SOLANA_CANONICAL_PASS_UNREADABLE: %w", err)
	}
	// Reads at finalized; not a knob: a rooted slot never rolls back, so any count is honest there.
	source, err := solana.NewRPCSource(rpc, solana.RPCSourceConfig{PassUnreadable: passUnreadable})
	if err != nil {
		return nil, fmt.Errorf("compose Solana source: %w", err)
	}
	return chainruntime.New(db, chainruntime.Spec[solana.Observation]{
		Name: "solana", Label: "Solana", Namespace: Namespace,
		References:     []string{MainnetReference, DevnetReference, TestnetReference},
		NativeDecimals: NativeDecimals, Stream: solana.Stream, Provider: provider,
		Source: source, SlowerThanLease: solana.NodeSlowerThanLease, FollowsParent: solana.HeightFollowsParent,
		VerifyIdentity: func(ctx context.Context) error {
			return VerifyGenesis(ctx, rpc, network.Reference)
		},
		LoadAssets: func(ctx context.Context) (chainruntime.Assets[solana.Observation], error) {
			return LoadAssets(ctx, db, network, config)
		},
	}, chainruntime.Network{
		BlockchainID: network.BlockchainID, Reference: network.Reference,
		Signer: network.Signer, OperatorOwnsSweep: true,
	}, config.shared())
}

// The scanner and the history lane must share this one decoder.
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

func VerifyGenesis(ctx context.Context, rpc NodeRPC, reference string) error {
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
