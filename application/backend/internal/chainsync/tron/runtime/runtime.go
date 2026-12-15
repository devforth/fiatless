package runtime

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	chainruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	historytron "github.com/devforth/fiatless/application/backend/internal/historybackfill/tron"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// CAIP-2 references: the last four bytes of each network's genesis block id.
const (
	MainnetReference = "0x2b6653dc"
	NileReference    = "0xcd8690dc"
	ShastaReference  = "0x94a9059e"

	Namespace      = "tron"
	NativeDecimals = 6

	provider = "tron-grpc"
)

type Config struct {
	Owner string
	// Tron's SR consensus solidifies a block after roughly 19 confirmations. No env tag: the chain reads it as decimal.
	RequiredConfirmations int64
	// A fork deeper than this is an incident, not a reorg.
	MaxReorgDepth uint64 `env:"TRON_CANONICAL_MAX_REORG_DEPTH, default=64"`
	// "<transaction id>@<block hash>" entries an operator proved harmless, as the halted-scanner page says.
	PassUnreadable string `env:"TRON_CANONICAL_PASS_UNREADABLE"`

	History historybackfill.Config
}

func (c Config) shared() chainruntime.Config {
	return chainruntime.Config{
		Owner: c.Owner, RequiredConfirmations: c.RequiredConfirmations, MaxReorgDepth: c.MaxReorgDepth,
		ConfirmationsSetting: "TRON_CANONICAL_CONFIRMATIONS", MaxReorgDepthSetting: "TRON_CANONICAL_MAX_REORG_DEPTH",
		ScannerPollInterval: 3 * time.Second, ScannerDrainTimeout: 60 * time.Second,
		ScannerLeaseDuration: 90 * time.Second, ScannerStaleAfter: 5 * time.Minute,
		// 60 steps must fit the 60 s drain timeout even at 0.6 s per block without the prefetch.
		LiveDrainMaxSteps:        60,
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

	// nil composes no history lane: every wallet stays 'pending' and is never swept.
	HistoryDiscovery historytron.Discovery
	// Judges each deposit wallet at its creation floor; nil leaves every one pending, never swept.
	Freshness historybackfill.FreshnessProbe

	// Nil reads every block in full. Its Watched is the network's tracked addresses and TRC-20 contracts, read here.
	Cheap *tron.CheapReads
}

type Bundle = chainruntime.Bundle[tron.Observation]

var (
	ErrNetworkMismatch = errors.New("Tron node serves a different network")
)

func New(db *gorm.DB, rpc tron.RPC, network Network, config Config) (*Bundle, error) {
	if db == nil || rpc == nil {
		return nil, errors.New("canonical Tron runtime requires a database and a node RPC")
	}
	// A deeper rewind could orphan the block an absence proof released a hold on.
	if config.MaxReorgDepth > tron.AbsenceProofDepth {
		return nil, fmt.Errorf(
			"TRON_CANONICAL_MAX_REORG_DEPTH exceeds %d, the depth the absence proofs trust: write at most %d and "+
				"recreate the api with the new environment", tron.AbsenceProofDepth, tron.AbsenceProofDepth)
	}
	passUnreadable, err := tron.ParsePassUnreadable(config.PassUnreadable)
	if err != nil {
		return nil, fmt.Errorf("TRON_CANONICAL_PASS_UNREADABLE: %w", err)
	}
	var cheap *tron.CheapReads
	if network.Cheap != nil {
		reads := *network.Cheap
		reads.Watched = Watched(db, network.BlockchainID)
		cheap = &reads
	}
	source, err := tron.NewRPCSource(rpc, tron.RPCSourceConfig{PassUnreadable: passUnreadable, Cheap: cheap})
	if err != nil {
		return nil, fmt.Errorf("compose Tron source: %w", err)
	}
	bundle, err := chainruntime.New(db, chainruntime.Spec[tron.Observation]{
		Name: "tron", Label: "Tron", Namespace: Namespace,
		References:     []string{MainnetReference, NileReference, ShastaReference},
		NativeDecimals: NativeDecimals, Stream: tron.Stream, Provider: provider,
		Source: scan.Envelopes[tron.Observation](source), SlowerThanLease: tron.NodeSlowerThanLease,
		VerifyIdentity: func(ctx context.Context) error {
			return VerifyGenesis(ctx, rpc, network.Reference)
		},
		LoadAssets: func(ctx context.Context) (chainruntime.Assets[tron.Observation], error) {
			return loadAssets(ctx, db, source.History(), network, config)
		},
	}, chainruntime.Network{
		BlockchainID: network.BlockchainID, Reference: network.Reference,
		Signer: network.Signer,
	}, config.shared())
	if err != nil {
		return nil, err
	}
	return bundle, nil
}

// The scanner and the history lane must share this one decoder.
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
	history, err := composeHistory(db, blocks, decoder, snapshot.Revision, network, config)
	if err != nil {
		return none, err
	}
	return chainruntime.Assets[tron.Observation]{
		Revision: snapshot.Revision, Decoder: decoder, History: history,
	}, nil
}

func composeHistory(
	db *gorm.DB, blocks historytron.BlockSource, decoder *tron.Decoder, revision int64, network Network, config Config,
) (*chainruntime.History, error) {
	if network.HistoryDiscovery == nil && network.Freshness == nil {
		return nil, nil
	}
	plan := historytron.EnrollmentPlan(
		network.BlockchainID, chainruntime.HistoryCheckpointMaximumAge, historybackfill.MaxAttempts)
	plan.Freshness = network.Freshness
	// Without Tronscan the node still probes deposit wallets; only the treasury's walk needs it.
	var adapter historybackfill.Adapter
	if network.HistoryDiscovery == nil {
		plan.Streams = nil
	} else {
		loader, err := historytron.NewSQLAssetLoader(db)
		if err != nil {
			return nil, fmt.Errorf("compose Tron history asset loader: %w", err)
		}
		if adapter, err = historytron.NewAdapter(
			network.BlockchainID, network.HistoryDiscovery, blocks, decoder, revision, loader, historytron.Config{},
		); err != nil {
			return nil, fmt.Errorf("compose Tron history adapter: %w", err)
		}
	}
	return chainruntime.ComposeHistory(db, "Tron", network.BlockchainID, chainruntime.HistoryLane{
		Adapter: adapter,
		Plan:    plan,
		Config:  config.History,
	})
}

// The scanner's tracked addresses, and every TRC-20 contract the network ever listed: a superset of any revision's, so
// a decoder that has not adopted the newest one yet still finds its logs read.
func Watched(db *gorm.DB, networkID uuid.UUID) func(context.Context) (tron.Watched, error) {
	return func(ctx context.Context) (tron.Watched, error) { return watched(ctx, db, networkID) }
}

func watched(ctx context.Context, db *gorm.DB, networkID uuid.UUID) (tron.Watched, error) {
	addresses, err := scan.TrackedAddresses(db.WithContext(ctx), networkID)
	if err != nil {
		return tron.Watched{}, err
	}
	var contracts []string
	if err := db.WithContext(ctx).Raw(`
		SELECT DISTINCT identity->>'contract_address' FROM chain_assets
		 WHERE blockchain_id = ? AND standard = ? AND identity->>'contract_address' IS NOT NULL
		 ORDER BY 1`, networkID, models.AssetStandardTronTRC20).Scan(&contracts).Error; err != nil {
		return tron.Watched{}, fmt.Errorf("list the network's TRC-20 contracts: %w", err)
	}
	set := make(map[string]struct{}, len(addresses))
	for _, address := range addresses {
		set[address] = struct{}{}
	}
	return tron.Watched{Addresses: set, Contracts: contracts}, nil
}

func VerifyGenesis(ctx context.Context, rpc tron.RPC, reference string) error {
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
