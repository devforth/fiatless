package runtime

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	chainruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/runtime"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	historyxrpl "github.com/devforth/fiatless/application/backend/internal/historybackfill/xrpl"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// XRPL's CAIP-2 references are network ordinals, not chain IDs or genesis hashes.
const (
	MainnetReference = "0"
	TestnetReference = "1"
	DevnetReference  = "2"

	Namespace      = "xrpl"
	NativeDecimals = runtimeassets.NativeDecimals

	provider = "xrpl-jsonrpc"
)

// Constants: a validated ledger is final at once, and a rewind deeper than one ledger means a
// forked or wrong-network node, which must halt the lane, not rewrite final ledgers.
const (
	RequiredConfirmations = int64(1)
	MaxReorgDepth         = uint64(1)
)

type Config struct {
	Owner string

	// A wallet is synchronized only if account_tx searched down to this; zero takes the network default.
	HistoryFloorLedger int64 `env:"XRPL_HISTORY_FLOOR_LEDGER"`
	History            historybackfill.Config
}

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

type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// nil means deposit-only.
	Signer *provisioning.SignerBinding

	// Own transport, so backfill and the live scanner cannot starve each other.
	// nil composes no history lane: every wallet stays 'pending' and is never swept.
	HistoryDiscovery historyxrpl.Discovery
	// Judges each deposit wallet at its creation floor; nil leaves every one pending, never swept.
	Freshness      historybackfill.FreshnessProbe
	HistoryLedgers historyxrpl.LedgerSource
}

type Bundle = chainruntime.Bundle[chainxrpl.Observation]

var (
	ErrNetworkMismatch = errors.New("XRPL node serves a different network")
)

func New(
	db *gorm.DB, node chainxrpl.SourceConfig, network Network, config Config,
) (*Bundle, error) {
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
		Signer: network.Signer,
	}, config.shared())
}

// The scanner and the history lane must share this one decoder.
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
	plan := historyxrpl.EnrollmentPlan(
		network.BlockchainID, chainruntime.HistoryCheckpointMaximumAge,
		historybackfill.MaxAttempts)
	plan.Freshness = network.Freshness
	return chainruntime.ComposeHistory(db, "XRPL", network.BlockchainID, chainruntime.HistoryLane{
		Adapter: adapter,
		Plan:    plan,
		Config:  config.History,
	})
}

func (c Config) floorLedger(reference string) int64 {
	if c.HistoryFloorLedger > 0 {
		return c.HistoryFloorLedger
	}
	if reference == MainnetReference {
		return historyxrpl.MainnetFloorLedger
	}
	return historyxrpl.DefaultFloorLedger
}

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
