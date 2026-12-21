package runtime

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtimeassets"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	chainruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	appconfig "github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	historybitcoin "github.com/devforth/fiatless/application/backend/internal/historybackfill/bitcoin"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// CAIP-2 references are the first 32 hex characters of each network's genesis hash (bip122).
const (
	MainnetReference  = "000000000019d6689c085ae165831e93"
	Testnet3Reference = "000000000933ea01ad0ee984209779ba"
	Testnet4Reference = "00000000da84f2bafbbc53dee25a72ae"
	SignetReference   = "00000008819873e925422c1ff0f99f7c"
	RegtestReference  = "0f9188f13cb7b2c71f2a335e3a4fc328"

	Namespace      = "bip122"
	NativeDecimals = 8
	Provider       = "bitcoin-core"
)

type NodeRPC interface {
	bitcoin.RPC
	bitcoin.ChainInfoRPC
}

type Config struct {
	Owner                 string
	RequiredConfirmations int64 `env:"BITCOIN_CANONICAL_CONFIRMATIONS, default=6"`
	// Below RequiredConfirmations: a confirmed coin may already be spent, which no rewind undoes.
	MaxReorgDepth uint64 `env:"BITCOIN_CANONICAL_MAX_REORG_DEPTH, default=5"`

	History historybackfill.Config
}

func (c Config) shared() chainruntime.Config {
	return chainruntime.Config{
		Owner: c.Owner, RequiredConfirmations: c.RequiredConfirmations, MaxReorgDepth: c.MaxReorgDepth,
		ConfirmationsSetting: "BITCOIN_CANONICAL_CONFIRMATIONS", MaxReorgDepthSetting: "BITCOIN_CANONICAL_MAX_REORG_DEPTH",
		ScannerPollInterval: 30 * time.Second, ScannerDrainTimeout: 120 * time.Second,
		ScannerLeaseDuration: 300 * time.Second, ScannerStaleAfter: 10 * time.Minute,
		LiveDrainMaxSteps:        10,
		LivePrefetchDepth:        8,
		ConfirmationPollInterval: 60 * time.Second, ConfirmationTimeout: 120 * time.Second,
		ConfirmationDrainMaxTransactions: 200,
		WatchdogPollInterval:             60 * time.Second, WatchdogTimeout: 30 * time.Second,
	}
}

type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// nil means deposit-only.
	Signer *provisioning.SignerBinding

	// Esplora only says which blocks touched an address; the node supplies their contents.
	// nil composes no history lane: no coin is ever swept and no withdrawal can be paid.
	HistoryDiscovery historybitcoin.Discovery
	// Judges each deposit wallet at its creation floor; nil leaves every one pending, never swept.
	Freshness historybackfill.FreshnessProbe

	// Only tests that invent blocks set it: the source then reads them unproven.
	TestBlocksWithoutProof bool
}

// Each network's work rules, by its genesis reference: every block read is held to them.
var networkParams = map[string]*chaincfg.Params{
	MainnetReference: &chaincfg.MainNetParams, Testnet3Reference: &chaincfg.TestNet3Params,
	Testnet4Reference: &chaincfg.TestNet4Params, SignetReference: &chaincfg.SigNetParams,
	RegtestReference: &chaincfg.RegressionNetParams,
}

type Bundle = chainruntime.Bundle[bitcoin.Observation]

var (
	ErrNetworkMismatch = errors.New("Bitcoin node serves a different network")
)

func New(db *gorm.DB, rpc NodeRPC, network Network, config Config) (*Bundle, error) {
	if db == nil || rpc == nil {
		return nil, errors.New("canonical Bitcoin runtime requires a database and a node RPC")
	}
	params, known := networkParams[network.Reference]
	if !known {
		return nil, fmt.Errorf("canonical Bitcoin runtime does not recognise network reference %q", network.Reference)
	}
	source, err := bitcoin.NewRPCSource(rpc, bitcoin.RPCSourceConfig{
		Params: params, TestBlocksWithoutProof: network.TestBlocksWithoutProof,
	})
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
		Signer: network.Signer,
	}, config.shared())
	if err != nil {
		return nil, err
	}
	if err := requireCountAboveDepth(db, network.BlockchainID, config); err != nil {
		return nil, err
	}
	return bundle, nil
}

// The depth New holds every Bitcoin count above; the console's confirmation policy door reads it too.
func ConfiguredMaxReorgDepth(ctx context.Context) (uint64, error) {
	var config Config
	if err := appconfig.ReadSettings(ctx, &config); err != nil {
		return 0, err
	}
	return config.MaxReorgDepth, nil
}

// A reorg as deep as the count takes back a confirmed coin, which may be spent by then; the stored policy governs,
// and BITCOIN_CANONICAL_CONFIRMATIONS seeds only a new network's.
func requireCountAboveDepth(db *gorm.DB, blockchainID uuid.UUID, config Config) error {
	var stored sql.NullInt64
	err := db.Raw(`
		SELECT policy.required_confirmation_count
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?`, blockchainID).Row().Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		if config.MaxReorgDepth >= uint64(config.RequiredConfirmations) { //nolint:gosec // G115: New held it to 1..10000
			return fmt.Errorf(
				"BITCOIN_CANONICAL_MAX_REORG_DEPTH %d must be below BITCOIN_CANONICAL_CONFIRMATIONS %d: lower the "+
					"depth, or raise the count, and recreate the api with the new environment",
				config.MaxReorgDepth, config.RequiredConfirmations)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the Bitcoin network's confirmation policy: %w", err)
	}
	if int64(config.MaxReorgDepth) >= stored.Int64 { //nolint:gosec // G115: New held it to 1..100000
		return fmt.Errorf(
			"BITCOIN_CANONICAL_MAX_REORG_DEPTH %d must be below the %d confirmations the network's confirmation "+
				"policy requires (BITCOIN_CANONICAL_CONFIRMATIONS seeds only a new network's policy): lower the depth, "+
				"or raise the count above it on the console's Confirmation Policies page",
			config.MaxReorgDepth, stored.Int64)
	}
	// A transaction keeps the count it was detected under, and lands again under it once reverted. Depth is from the
	// node's head, which a rewind does not lower. A count of 1 has no depth below it, so it never refuses.
	var captured sql.NullInt64
	if err := db.Raw(`
		SELECT min(ct.required_confirmation_count)
		  FROM chain_transactions AS ct
		  JOIN chain_sync_checkpoints AS checkpoint
		    ON checkpoint.blockchain_id = ct.blockchain_id AND checkpoint.stream = ?
		 WHERE ct.blockchain_id = ? AND ct.required_confirmation_count BETWEEN 2 AND ?
		   AND (ct.state IN ('detected', 'confirming', 'reverted')
		     OR (ct.state = 'confirmed'
		         AND ct.inclusion_position > GREATEST(checkpoint.next_position - 1, checkpoint.observed_position) - ?))`,
		bitcoin.Stream, blockchainID, config.MaxReorgDepth, config.MaxReorgDepth).Row().Scan(&captured); err != nil {
		return fmt.Errorf("read the counts the Bitcoin network's transactions were detected under: %w", err)
	}
	if captured.Valid {
		return fmt.Errorf(
			"BITCOIN_CANONICAL_MAX_REORG_DEPTH %d reaches transactions detected under an earlier count of %d: "+
				"lower the depth below %d until they are confirmed deeper than the depth you want",
			config.MaxReorgDepth, captured.Int64, captured.Int64)
	}
	return nil
}

// The scanner and the history lane must share this one decoder.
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
	plan := historybitcoin.EnrollmentPlan(
		network.BlockchainID, chainruntime.HistoryCheckpointMaximumAge,
		historybackfill.MaxAttempts)
	plan.Freshness = network.Freshness
	return chainruntime.ComposeHistory(db, "Bitcoin", network.BlockchainID, chainruntime.HistoryLane{
		Adapter:    adapter,
		Plan:       plan,
		Config:     config.History,
		PageWriter: func(w *canonical.Writer) (historybackfill.PageWriter, error) { return historybitcoin.NewPageWriter(w) },
	})
}

type node struct {
	rpc       NodeRPC
	reference string
}

func (n node) verifyGenesis(ctx context.Context) error {
	hash, err := n.rpc.BlockHash(ctx, 0)
	if err != nil {
		return fmt.Errorf("read Bitcoin genesis hash: %w", err)
	}
	hash = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(hash), "0x"))
	if len(hash) != 64 || !strings.HasPrefix(hash, n.reference) {
		// A hash, or what it is not: other text there can quote the request's keyed path.
		if _, err := hex.DecodeString(hash); err != nil || len(hash) != 64 {
			hash = "no 64-character hash"
		}
		return fmt.Errorf("%w: node genesis %s is not %q", ErrNetworkMismatch, hash, n.reference)
	}
	return nil
}

// Runs once the resume position is known and before any checkpoint is written.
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
