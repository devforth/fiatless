// Package runtime composes the canonical EVM live, historical, confirmation,
// and health components into one immutable all-or-nothing bundle.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/checkpointhealth"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/evm/runtimeassets"
	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/historybackfill"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	defaultMaxReorgDepth      = 128
	defaultHistoryMaxAttempts = 10
	defaultEnrollmentLimit    = 100
	maximumEnrollmentLimit    = 10_000
	maximumCanonicalNetworks  = 128
)

var ErrInvalidConfiguration = errors.New("invalid canonical EVM runtime configuration")

// Node is the authoritative node capability required before any scanner,
// signer, or historical adapter is admitted into the runtime.
type Node interface {
	chainevm.RPC
	runtimeconfig.ChainIDRPC
}

// Network freezes every externally constructed dependency for one concrete
// EVM network. Numeric and UUID identities must both be unique in a bundle.
type Network struct {
	BlockchainID     uuid.UUID
	ChainID          int64
	NodeProvider     string
	Node             Node
	History          historyevm.Client
	TerminalVerifier historyevm.TerminalVerifier
}

// Config is shared across the networks in one process; per-network policy and
// assets come from immutable database heads. Zero values are resolved by
// resolveConfig.
type Config struct {
	Owner                         string
	MaxReorgDepth                 uint64 `env:"EVM_MAX_REORG_DEPTH"`
	CheckpointMaximumAge          time.Duration
	HistoryMaximumAttempts        int `env:"EVM_HISTORY_MAXIMUM_ATTEMPTS"`
	ExistingWalletEnrollmentLimit int
	HistoryTaskTimeout            time.Duration
	History                       historybackfill.Config
	Schedule                      runtimeconfig.ScheduleConfig
}

type networkRuntime struct {
	id                uuid.UUID
	chainID           int64
	allowlistRevision int64
	node              Node
	terminalVerifier  historyevm.TerminalVerifier
	scanner           *scan.Scanner[chainevm.Observation]
	watchdog          *checkpointhealth.Watchdog
}

// Bundle is immutable after construction.
type Bundle struct {
	db              *gorm.DB
	networks        []networkRuntime
	networkIDs      []uuid.UUID
	processor       *confirmationworker.Processor
	historyWorker   *historybackfill.Worker
	activation      *historybackfill.ActivationEnqueuer
	schedule        runtimeconfig.ScheduleConfig
	historyTimeout  time.Duration
	enrollmentLimit int
	provisioned     atomic.Bool
}

type preparedNetwork struct {
	configured Network
	snapshot   runtimeconfig.Snapshot
	source     *chainevm.RPCSource
}

// NewBundle validates every network before returning any runtime; it reads
// but never writes, which Provision owns.
func NewBundle(ctx context.Context, db *gorm.DB, networks []Network, config Config) (*Bundle, error) {
	if interfaceNil(ctx) {
		return nil, fmt.Errorf("%w: context is required", ErrInvalidConfiguration)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if db == nil || len(networks) == 0 || len(networks) > maximumCanonicalNetworks {
		return nil, fmt.Errorf("%w: database and 1..%d networks are required", ErrInvalidConfiguration, maximumCanonicalNetworks)
	}
	resolved, err := resolveConfig(config)
	if err != nil {
		return nil, err
	}

	configured := append([]Network(nil), networks...)
	sort.Slice(configured, func(i, j int) bool {
		return configured[i].BlockchainID.String() < configured[j].BlockchainID.String()
	})
	seenNetworks := make(map[uuid.UUID]struct{}, len(configured))
	seenChainIDs := make(map[int64]uuid.UUID, len(configured))
	for _, network := range configured {
		if err := validateNetwork(network); err != nil {
			return nil, err
		}
		if _, duplicate := seenNetworks[network.BlockchainID]; duplicate {
			return nil, fmt.Errorf("%w: duplicate blockchain %s", ErrInvalidConfiguration, network.BlockchainID)
		}
		if incumbent, duplicate := seenChainIDs[network.ChainID]; duplicate {
			return nil, fmt.Errorf("%w: chain ID %d is shared by %s and %s", ErrInvalidConfiguration, network.ChainID, incumbent, network.BlockchainID)
		}
		seenNetworks[network.BlockchainID] = struct{}{}
		seenChainIDs[network.ChainID] = network.BlockchainID
	}

	prepared := make([]preparedNetwork, 0, len(configured))
	for _, network := range configured {
		boundChainID, err := runtimeconfig.LoadEVMRuntimeIdentity(ctx, db, network.BlockchainID)
		if err != nil {
			return nil, fmt.Errorf("%w: network %s runtime identity: %v", ErrInvalidConfiguration, network.BlockchainID, err)
		}
		if boundChainID != network.ChainID {
			return nil, fmt.Errorf(
				"%w: network %s runtime identity eip155:%d differs from configured eip155:%d",
				ErrInvalidConfiguration, network.BlockchainID, boundChainID, network.ChainID,
			)
		}
		if err := runtimeconfig.VerifyRPCChainID(ctx, network.Node, network.ChainID); err != nil {
			return nil, fmt.Errorf("%w: network %s node identity: %v", ErrInvalidConfiguration, network.BlockchainID, err)
		}
		snapshot, err := runtimeconfig.LoadEVMRuntimeSnapshot(ctx, db, network.BlockchainID)
		if err != nil {
			return nil, fmt.Errorf("%w: network %s runtime snapshot: %v", ErrInvalidConfiguration, network.BlockchainID, err)
		}
		source, err := chainevm.NewRPCSource(network.Node, chainevm.RPCSourceConfig{
			ChainID:             bigChainID(network.ChainID),
			RequireSafeTag:      snapshot.Policy.RequireSafeTag(),
			RequireFinalizedTag: snapshot.Policy.RequireFinalizedTag(),
		})
		if err != nil {
			return nil, fmt.Errorf("%w: network %s node source: %v", ErrInvalidConfiguration, network.BlockchainID, err)
		}
		if _, err := source.Heads(ctx); err != nil {
			return nil, fmt.Errorf("%w: network %s finality-tag preflight: %v", ErrInvalidConfiguration, network.BlockchainID, err)
		}
		prepared = append(prepared, preparedNetwork{configured: network, snapshot: snapshot, source: source})
	}

	writerOptions := make([]canonical.Option, 0, len(prepared))
	for _, network := range prepared {
		writerOptions = append(
			writerOptions,
			canonical.WithAddressMode(network.configured.BlockchainID, canonical.AddressCaseInsensitive),
			canonical.WithExpectedConfirmationPolicy(
				network.configured.BlockchainID,
				network.snapshot.Policy.ID,
				network.snapshot.Policy.Version,
			),
		)
	}
	writer, err := canonical.NewWriter(db, writerOptions...)
	if err != nil {
		return nil, fmt.Errorf("%w: canonical writer: %v", ErrInvalidConfiguration, err)
	}
	processor, err := confirmationworker.NewProcessor(db, resolved.Owner+":confirmation")
	if err != nil {
		return nil, fmt.Errorf("%w: confirmation processor: %v", ErrInvalidConfiguration, err)
	}
	assetLoader, err := historyevm.NewSQLAssetLoader(db)
	if err != nil {
		return nil, fmt.Errorf("%w: history asset loader: %v", ErrInvalidConfiguration, err)
	}

	runtimes := make([]networkRuntime, 0, len(prepared))
	allAdapters := make([]historybackfill.Adapter, 0, len(prepared)*2)
	plans := make([]historybackfill.ActivationPlan, 0, len(prepared))
	networkIDs := make([]uuid.UUID, 0, len(prepared))
	for _, network := range prepared {
		decoder, err := network.snapshot.Assets.Decoder()
		if err != nil {
			return nil, fmt.Errorf("%w: network %s decoder: %v", ErrInvalidConfiguration, network.configured.BlockchainID, err)
		}
		var source scan.Source[chainevm.Observation] = network.source
		if resolved.Schedule.LivePrefetchDepth > 0 {
			source = scan.NewPrefetchSource[chainevm.Observation](source, resolved.Schedule.LivePrefetchDepth)
		}
		scanner, err := scan.NewScanner[chainevm.Observation](db, source, decoder, writer, scan.Config{
			Stream:            chainevm.Stream,
			BlockchainID:      network.configured.BlockchainID,
			AllowlistRevision: network.snapshot.Assets.Revision,
			Owner:             resolved.Owner + ":" + network.configured.BlockchainID.String(),
			Provider:          network.configured.NodeProvider,
			LeaseDuration:     resolved.Schedule.ScannerLeaseDuration,
			CleanupTimeout:    resolved.Schedule.ScannerCleanupTimeout,
			MaxReorgDepth:     resolved.MaxReorgDepth,
			ReorgProjector:    processor,
			AddressMode:       canonical.AddressCaseInsensitive,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: network %s scanner: %v", ErrInvalidConfiguration, network.configured.BlockchainID, err)
		}
		// An asset admitted from the console publishes and adopts a new
		// revision while this process runs; the scanner follows it by loading
		// the network's snapshot again instead of failing every tick until a
		// restart. The history lane needs no rebuild: its adapters read each
		// job's assets by the job's own revision (historyevm.SQLAssetLoader).
		blockchainID := network.configured.BlockchainID
		scanner.SetReloader(func(ctx context.Context, revision int64) (scan.Decoder[chainevm.Observation], error) {
			return reloadDecoder(ctx, db, blockchainID, revision)
		})
		watchdog, err := checkpointhealth.NewWatchdog(
			db, network.configured.BlockchainID, chainevm.Stream, resolved.Schedule.ScannerStaleAfter,
		)
		if err != nil {
			return nil, fmt.Errorf("%w: network %s watchdog: %v", ErrInvalidConfiguration, network.configured.BlockchainID, err)
		}
		adapters, err := historyevm.NewAdapters(
			network.configured.BlockchainID,
			network.configured.ChainID,
			network.configured.History,
			network.source,
			assetLoader,
			historyevm.Config{TerminalVerifier: network.configured.TerminalVerifier},
		)
		if err != nil {
			return nil, fmt.Errorf("%w: network %s history adapters: %v", ErrInvalidConfiguration, network.configured.BlockchainID, err)
		}
		streams := make(map[string]int, len(adapters))
		for _, adapter := range adapters {
			streams[adapter.Key().Stream]++
		}
		if len(adapters) != 2 || streams[historyevm.StreamTxList] != 1 || streams[historyevm.StreamTokenTx] != 1 {
			return nil, fmt.Errorf("%w: network %s history stream parity is not txlist+tokentx", ErrInvalidConfiguration, network.configured.BlockchainID)
		}
		allAdapters = append(allAdapters, adapters...)
		plans = append(plans, historybackfill.EVMActivationPlan(
			network.configured.BlockchainID, resolved.CheckpointMaximumAge, resolved.HistoryMaximumAttempts,
		))
		runtimes = append(runtimes, networkRuntime{
			id: network.configured.BlockchainID, chainID: network.configured.ChainID,
			allowlistRevision: network.snapshot.Assets.Revision,
			node:              network.configured.Node, terminalVerifier: network.configured.TerminalVerifier,
			scanner: scanner, watchdog: watchdog,
		})
		networkIDs = append(networkIDs, network.configured.BlockchainID)
	}

	registry, err := historybackfill.NewRegistry(allAdapters...)
	if err != nil {
		return nil, fmt.Errorf("%w: history registry: %v", ErrInvalidConfiguration, err)
	}
	pageWriter, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		return nil, fmt.Errorf("%w: history page writer: %v", ErrInvalidConfiguration, err)
	}
	historyStore, err := historybackfill.NewSQLStore(db, pageWriter)
	if err != nil {
		return nil, fmt.Errorf("%w: history store: %v", ErrInvalidConfiguration, err)
	}
	historyWorker, err := historybackfill.NewWorker(historyStore, registry, resolved.History)
	if err != nil {
		return nil, fmt.Errorf("%w: history worker: %v", ErrInvalidConfiguration, err)
	}
	activation, err := historybackfill.NewActivationEnqueuer(plans...)
	if err != nil {
		return nil, fmt.Errorf("%w: history activation plans: %v", ErrInvalidConfiguration, err)
	}

	return &Bundle{
		db: db, networks: runtimes, networkIDs: networkIDs, processor: processor,
		historyWorker: historyWorker, activation: activation,
		schedule: resolved.Schedule, historyTimeout: resolved.HistoryTaskTimeout,
		enrollmentLimit: resolved.ExistingWalletEnrollmentLimit,
	}, nil
}

// Provision establishes the authoritative H/H+1 checkpoint for every network
// before any recurring task or wallet activation is allowed to run.
func (b *Bundle) Provision(ctx context.Context) error {
	if b == nil || interfaceNil(ctx) {
		return fmt.Errorf("%w: runtime bundle is unavailable", ErrInvalidConfiguration)
	}
	// Reverify node identity before the first anchor is persisted, so a
	// misrouted endpoint fails with zero startup writes.
	for _, network := range b.networks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := runtimeconfig.VerifyRPCChainID(ctx, network.node, network.chainID); err != nil {
			return fmt.Errorf("provision canonical EVM network %s node identity: %w", network.id, err)
		}
	}
	scanners := make([]scan.ProvisionScanner, len(b.networks))
	for index := range b.networks {
		scanners[index] = b.networks[index].scanner
	}
	if _, err := scan.ProvisionAllWithPreflight(ctx, b.preflightHistoryCoverage, scanners...); err != nil {
		return fmt.Errorf("provision canonical EVM network set: %w", err)
	}
	b.provisioned.Store(true)
	return nil
}

func (b *Bundle) preflightHistoryCoverage(
	ctx context.Context,
	boundaries []scan.ProvisionBoundary,
) error {
	if len(boundaries) != len(b.networks) {
		return fmt.Errorf("%w: provisioning boundary set differs from runtime network set", ErrInvalidConfiguration)
	}
	streams := [...]string{historyevm.StreamTxList, historyevm.StreamTokenTx}
	for index, boundary := range boundaries {
		network := b.networks[index]
		if boundary.BlockchainID != network.id || boundary.AllowlistRevision != network.allowlistRevision {
			return fmt.Errorf("%w: provisioning boundary identity differs from runtime snapshot", ErrInvalidConfiguration)
		}
		for _, stream := range streams {
			_, err := historyevm.VerifyTerminalCoverage(ctx, network.terminalVerifier, historyevm.TerminalVerificationRequest{
				BlockchainID: network.id, ChainID: network.chainID,
				Provider: historyevm.ProviderEtherscanV2, Stream: stream,
				FrozenPosition: boundary.Position, FrozenBlockHash: boundary.BlockHash,
				AllowlistRevision: network.allowlistRevision,
			})
			if err == nil {
				continue
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			// This gate catches a provider that cannot ANSWER for the boundary
			// (unreachable, wrong key, wrong chain, indexed below H). A verifier
			// that reports, permanently, that it cannot prove completion is a
			// different question: Adapter.verifyTerminal turns that into a
			// permanent job failure, and blocking the deposit lane on it would
			// change nothing.
			if errors.Is(err, historyevm.ErrTerminalCoverageUnprovable) {
				continue
			}
			return fmt.Errorf(
				"network %s history stream %s terminal coverage is unavailable",
				network.id, stream,
			)
		}
	}
	return nil
}

// reloadDecoder is one network's scan.Reloader: the snapshot loaded again,
// exactly as composition loads it, for the revision the checkpoint adopted.
// The loader reads the newest activated revision; if that is not the one the
// checkpoint is on, something published in between and the scanner retries
// on its next tick rather than decode with a token map the checkpoint never
// adopted.
func reloadDecoder(
	ctx context.Context, db *gorm.DB, blockchainID uuid.UUID, revision int64,
) (scan.Decoder[chainevm.Observation], error) {
	snapshot, err := runtimeassets.Load(ctx, db, blockchainID)
	if err != nil {
		return nil, err
	}
	if snapshot.Revision != revision {
		return nil, fmt.Errorf(
			"EVM network %s loader read allowlist revision %d, the checkpoint adopted %d",
			blockchainID, snapshot.Revision, revision)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return nil, err
	}
	return decoder, nil
}

// Ready reports whether Provision succeeded; Tasks and wallet activation are
// unavailable until it did.
func (b *Bundle) Ready() bool {
	return b != nil && b.provisioned.Load()
}

// LiveRevisions answers, per provisioned network, the allowlist revision its
// scanner decodes with right now: the one it was composed on until an
// adoption moves it.
func (b *Bundle) LiveRevisions() map[uuid.UUID]func() int64 {
	if !b.Ready() {
		return nil
	}
	revisions := make(map[uuid.UUID]func() int64, len(b.networks))
	for _, network := range b.networks {
		revisions[network.id] = network.scanner.Revision
	}
	return revisions
}

// NetworkIDs returns the exact, deterministic runtime coverage set.
func (b *Bundle) NetworkIDs() []uuid.UUID {
	if b == nil {
		return nil
	}
	return append([]uuid.UUID(nil), b.networkIDs...)
}

// ActivationHook is the atomic wallet-allocation/history handoff for exactly
// the networks returned by NetworkIDs.
func (b *Bundle) ActivationHook() walletallocation.ActivationHook {
	if !b.Ready() {
		return nil
	}
	return b.activation
}

// EnqueueExistingWallets performs one bounded canonical-cutover pass over the
// provisioned network set.
func (b *Bundle) EnqueueExistingWallets(
	ctx context.Context,
	limit int,
) (historybackfill.ExistingWalletEnrollmentResult, error) {
	if !b.Ready() {
		return historybackfill.ExistingWalletEnrollmentResult{}, fmt.Errorf(
			"%w: runtime bundle is not provisioned", ErrInvalidConfiguration,
		)
	}
	return b.activation.EnqueueExistingWallets(ctx, b.db, b.networkIDs, limit)
}

// Tasks returns three canonical jobs per network plus one global
// historical-page worker.
func (b *Bundle) Tasks() []tasks.Task {
	if !b.Ready() {
		return nil
	}
	out := make([]tasks.Task, 0, len(b.networks)*3+1)
	for _, configured := range b.networks {
		network := configured
		liveCycle := b.schedule.ScannerPollInterval
		out = append(out, tasks.Task{
			Name:    "canonical-evm-live-" + network.id.String(),
			Timeout: b.schedule.ScannerDrainTimeout, CycleDelay: &liveCycle,
			Do: func(ctx context.Context) error {
				_, err := scan.Drain(ctx, network.scanner, b.schedule.LiveDrainMaxSteps)
				return err
			},
		})
		confirmationCycle := b.schedule.ConfirmationPollInterval
		out = append(out, tasks.Task{
			Name:    "canonical-evm-confirmation-" + network.id.String(),
			Timeout: b.schedule.ConfirmationTimeout, CycleDelay: &confirmationCycle,
			Do: func(ctx context.Context) error {
				_, err := confirmationworker.Drain(
					ctx, b.processor, network.id, chainevm.Stream,
					b.schedule.ConfirmationDrainMaxTransactions,
				)
				return err
			},
		})
		watchdogCycle := b.schedule.WatchdogPollInterval
		out = append(out, tasks.Task{
			Name:    "canonical-evm-watchdog-" + network.id.String(),
			Timeout: b.schedule.WatchdogTimeout, CycleDelay: &watchdogCycle,
			Do: func(ctx context.Context) error {
				_, err := network.watchdog.RunOnce(ctx)
				return err
			},
		})
	}
	historyCycle := b.historyWorker.Config().PollPeriod
	out = append(out, tasks.Task{
		Name: "canonical-evm-history-backfill", Timeout: b.historyTimeout,
		CycleDelay: &historyCycle, Do: func(ctx context.Context) error {
			// Never the two calls in sequence: one wallet that can never be
			// enrolled would starve every existing job of its pages.
			return historybackfill.DrainWithEnrollment(
				ctx, b.db, b.activation, b.historyWorker, b.networkIDs, b.enrollmentLimit,
			)
		},
	})
	return out
}

func resolveConfig(config Config) (Config, error) {
	config.Owner = strings.TrimSpace(config.Owner)
	if config.Owner == "" {
		hostname, _ := os.Hostname()
		hostname = strings.TrimSpace(hostname)
		if hostname == "" {
			hostname = "fiatless"
		}
		config.Owner = hostname + ":" + uuid.NewString()
	}
	if len(config.Owner) > 200 {
		return Config{}, fmt.Errorf("%w: runtime owner exceeds 200 characters", ErrInvalidConfiguration)
	}
	if config.MaxReorgDepth == 0 {
		config.MaxReorgDepth = defaultMaxReorgDepth
	}
	if config.CheckpointMaximumAge == 0 {
		config.CheckpointMaximumAge = historybackfill.DefaultCheckpointMaximumAge
	}
	if config.CheckpointMaximumAge < time.Second {
		return Config{}, fmt.Errorf("%w: checkpoint maximum age must be at least one second", ErrInvalidConfiguration)
	}
	if config.HistoryMaximumAttempts == 0 {
		config.HistoryMaximumAttempts = defaultHistoryMaxAttempts
	}
	if config.HistoryMaximumAttempts < 1 || config.HistoryMaximumAttempts > 1000 {
		return Config{}, fmt.Errorf("%w: history maximum attempts must be between 1 and 1000", ErrInvalidConfiguration)
	}
	if config.ExistingWalletEnrollmentLimit == 0 {
		config.ExistingWalletEnrollmentLimit = defaultEnrollmentLimit
	}
	if config.ExistingWalletEnrollmentLimit < 1 || config.ExistingWalletEnrollmentLimit > maximumEnrollmentLimit {
		return Config{}, fmt.Errorf(
			"%w: existing-wallet enrollment limit must be between 1 and %d",
			ErrInvalidConfiguration, maximumEnrollmentLimit,
		)
	}
	if !config.History.Enabled {
		return Config{}, fmt.Errorf("%w: canonical history worker cannot be disabled", ErrInvalidConfiguration)
	}
	if err := config.History.Validate(); err != nil {
		return Config{}, fmt.Errorf("%w: history worker: %v", ErrInvalidConfiguration, err)
	}
	resolvedSchedule, err := runtimeconfig.ResolveSchedule(config.Schedule)
	if err != nil {
		return Config{}, fmt.Errorf("%w: %v", ErrInvalidConfiguration, err)
	}
	config.Schedule = resolvedSchedule
	taskTimeout, err := config.History.ResolveTaskTimeout(config.HistoryTaskTimeout)
	if err != nil {
		return Config{}, fmt.Errorf("%w: %v", ErrInvalidConfiguration, err)
	}
	config.HistoryTaskTimeout = taskTimeout
	return config, nil
}

func validateNetwork(network Network) error {
	trimmedProvider := strings.TrimSpace(network.NodeProvider)
	if network.BlockchainID == uuid.Nil || network.ChainID <= 0 ||
		trimmedProvider == "" || network.NodeProvider != trimmedProvider || len(network.NodeProvider) > 100 ||
		interfaceNil(network.Node) || interfaceNil(network.History) || interfaceNil(network.TerminalVerifier) {
		return fmt.Errorf("%w: canonical network identity, node, history provider, and terminal verifier are required", ErrInvalidConfiguration)
	}
	if network.TerminalVerifier.Name() == "" {
		return fmt.Errorf("%w: network %s terminal verifier has no name", ErrInvalidConfiguration, network.BlockchainID)
	}
	// History reads every value it writes from the node by hash; refuse at
	// startup rather than failing every page at run time.
	if _, byHash := network.Node.(chainevm.TransactionRPC); !byHash {
		return fmt.Errorf(
			"%w: network %s node cannot answer eth_getTransactionByHash, which historical import requires",
			ErrInvalidConfiguration, network.BlockchainID,
		)
	}
	return nil
}

func interfaceNil(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func bigChainID(chainID int64) *big.Int {
	return big.NewInt(chainID)
}

var _ walletallocation.ActivationHook = (*historybackfill.ActivationEnqueuer)(nil)
