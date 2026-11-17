package runtime

import (
	"context"
	"encoding/json"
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
	// Bounds a node that hangs tracing an empty head block; no answer leaves it to the first traced block.
	traceProbeTimeout = 10 * time.Second

	defaultMaxReorgDepth      = 128
	defaultHistoryMaxAttempts = 10
	defaultEnrollmentLimit    = 100
	maximumEnrollmentLimit    = 10_000
	maximumCanonicalNetworks  = 128
)

var ErrInvalidConfiguration = errors.New("invalid canonical EVM runtime configuration")

type Node interface {
	chainevm.RPC
	runtimeconfig.ChainIDRPC
}

type Network struct {
	BlockchainID     uuid.UUID
	ChainID          int64
	NodeProvider     string
	Node             Node
	History          historyevm.Client
	TerminalVerifier historyevm.TerminalVerifier
	// Blocks read ahead of the scanner; zero takes the schedule's depth.
	PrefetchDepth int
	// How often the live scanner looks for blocks, at most the schedule's poll; zero takes it. A drain starts no step after it.
	ScannerPollInterval time.Duration
	// Mainnet: a block with transactions is never committed without its traces.
	RequireTraces bool
	// The latency each of a block's reads must stay well under to keep pace, named when a run ends before its first
	// block; zero names the run's budget alone.
	NodeCallBound time.Duration
}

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
	opStack           bool
	node              Node
	terminalVerifier  historyevm.TerminalVerifier
	scanner           *scan.Scanner[chainevm.Observation]
	watchdog          *checkpointhealth.Watchdog
	source            *chainevm.RPCSource
	poll              time.Duration
	callBound         time.Duration
}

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
	reorgDepth      uint64
	provisioned     atomic.Bool
}

type preparedNetwork struct {
	configured Network
	snapshot   runtimeconfig.Snapshot
	source     *chainevm.RPCSource
}

// Reads only; Provision owns every write.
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
		if err := validateNetwork(network, resolved.Schedule.ScannerPollInterval); err != nil {
			return nil, networkFailure(network.BlockchainID, err)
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
		// Each network's reads have their own bound, so a stuck node leaves out its network and no other.
		ctx, cancel := context.WithTimeout(ctx, scan.ProvisionReadTimeout)
		defer cancel()
		boundChainID, err := runtimeconfig.LoadEVMRuntimeIdentity(ctx, db, network.BlockchainID)
		if err != nil {
			return nil, networkFailure(network.BlockchainID, fmt.Errorf("%w: network %s runtime identity: %v", ErrInvalidConfiguration, network.BlockchainID, err))
		}
		if boundChainID != network.ChainID {
			return nil, networkFailure(network.BlockchainID, fmt.Errorf(
				"%w: network %s runtime identity eip155:%d differs from configured eip155:%d",
				ErrInvalidConfiguration, network.BlockchainID, boundChainID, network.ChainID,
			))
		}
		if err := runtimeconfig.VerifyRPCChainID(ctx, network.Node, network.ChainID); err != nil {
			return nil, networkFailure(network.BlockchainID, fmt.Errorf("%w: network %s node identity: %v", ErrInvalidConfiguration, network.BlockchainID, err))
		}
		opStack, err := chainevm.DetectOPStack(ctx, network.Node)
		if err != nil {
			return nil, networkFailure(network.BlockchainID, fmt.Errorf("%w: network %s OP-stack check: %v", ErrInvalidConfiguration, network.BlockchainID, err))
		}
		snapshot, err := runtimeconfig.LoadEVMRuntimeSnapshot(ctx, db, network.BlockchainID)
		if err != nil {
			return nil, networkFailure(network.BlockchainID, fmt.Errorf("%w: network %s runtime snapshot: %v", ErrInvalidConfiguration, network.BlockchainID, err))
		}
		traceMethod, err := lastTraceMethod(ctx, db, network.BlockchainID)
		if err != nil {
			return nil, networkFailure(network.BlockchainID, fmt.Errorf("%w: network %s trace method: %v", ErrInvalidConfiguration, network.BlockchainID, err))
		}
		var confirmations uint64
		if count := snapshot.Policy.RequiredConfirmationCount; count != nil {
			confirmations = uint64(*count)
		}
		source, err := chainevm.NewRPCSource(network.Node, chainevm.RPCSourceConfig{
			ChainID:             bigChainID(network.ChainID),
			RequireSafeTag:      snapshot.Policy.RequireSafeTag(),
			RequireFinalizedTag: snapshot.Policy.RequireFinalizedTag(),
			OPStack:             opStack,
			RequireTraces:       network.RequireTraces,
			TraceMethod:         traceMethod,
			Confirmations:       confirmations,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: network %s node source: %v", ErrInvalidConfiguration, network.BlockchainID, err)
		}
		heads, err := source.Heads(ctx)
		if err != nil {
			return nil, networkFailure(network.BlockchainID, fmt.Errorf("%w: network %s finality-tag preflight: %v", ErrInvalidConfiguration, network.BlockchainID, err))
		}
		probeCtx, cancelProbe := context.WithTimeout(ctx, traceProbeTimeout)
		source.ProbeTraces(probeCtx, heads.Observed.Position)
		cancelProbe()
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
	processor.AnnounceEveryPayout()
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
		prefetchDepth := network.configured.PrefetchDepth
		if prefetchDepth == 0 {
			prefetchDepth = resolved.Schedule.LivePrefetchDepth
		}
		scanner, err := scan.NewScanner[chainevm.Observation](db, scan.Envelopes[chainevm.Observation](network.source), decoder, writer, scan.Config{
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
			// Behind the head, a head read per block cost a quarter of the node budget and a round trip per step.
			HeadsReuse:    chainevm.DefaultHeadsMemoWindow,
			PrefetchDepth: prefetchDepth,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: network %s scanner: %v", ErrInvalidConfiguration, network.configured.BlockchainID, err)
		}
		// A console admission adopts a new revision at run time; the scanner reloads its decoder.
		// History needs no rebuild: each job reads assets by its own revision.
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
		poll := network.configured.ScannerPollInterval
		if poll == 0 {
			poll = resolved.Schedule.ScannerPollInterval
		}
		runtimes = append(runtimes, networkRuntime{
			id: network.configured.BlockchainID, chainID: network.configured.ChainID,
			allowlistRevision: network.snapshot.Assets.Revision,
			node:              network.configured.Node, terminalVerifier: network.configured.TerminalVerifier,
			scanner: scanner, watchdog: watchdog, opStack: network.source.OPStack(), source: network.source,
			poll: poll, callBound: network.configured.NodeCallBound,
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
		enrollmentLimit: resolved.ExistingWalletEnrollmentLimit, reorgDepth: resolved.MaxReorgDepth,
	}, nil
}

// The deepest reorg every network's scanner follows.
func (b *Bundle) MaxReorgDepth() uint64 { return b.reorgDepth }

func (b *Bundle) Provision(ctx context.Context) error {
	if b == nil || interfaceNil(ctx) {
		return fmt.Errorf("%w: runtime bundle is unavailable", ErrInvalidConfiguration)
	}
	// Verify node identity before any write, so a misrouted endpoint writes nothing.
	for _, network := range b.networks {
		if err := ctx.Err(); err != nil {
			return err
		}
		readCtx, cancel := context.WithTimeout(ctx, scan.ProvisionReadTimeout)
		err := runtimeconfig.VerifyRPCChainID(readCtx, network.node, network.chainID)
		cancel()
		if err != nil {
			return networkFailure(network.id, fmt.Errorf("provision canonical EVM network %s node identity: %w", network.id, err))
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
			readCtx, cancel := context.WithTimeout(ctx, scan.ProvisionReadTimeout)
			_, err := historyevm.VerifyTerminalCoverage(readCtx, network.terminalVerifier, historyevm.TerminalVerificationRequest{
				BlockchainID: network.id, ChainID: network.chainID,
				Provider: historyevm.ProviderEtherscanV2, Stream: stream,
				FrozenPosition: boundary.Position, FrozenBlockHash: boundary.BlockHash,
				AllowlistRevision: network.allowlistRevision,
			})
			cancel()
			if err == nil {
				continue
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			// Unprovable coverage fails the history job for good; blocking the deposit lane on it gains nothing.
			if errors.Is(err, historyevm.ErrTerminalCoverageUnprovable) {
				continue
			}
			return networkFailure(network.id, fmt.Errorf(
				"network %s history stream %s terminal coverage is unavailable",
				network.id, stream,
			))
		}
	}
	return nil
}

// The method the scanner's last block was read with, so a restart keeps it; "" before any.
func lastTraceMethod(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID) (string, error) {
	var method string
	err := db.WithContext(ctx).Raw(`
		SELECT COALESCE(block.metadata->>?, '')
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN chain_blocks AS block ON block.id = checkpoint.last_block_id
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = ?`,
		chainevm.TraceMethodKey, blockchainID, chainevm.Stream).Scan(&method).Error
	return method, err
}

// Any revision but the checkpoint's means a publish raced: retry next tick, never decode with it.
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

func (b *Bundle) Ready() bool {
	return b != nil && b.provisioned.Load()
}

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

func (b *Bundle) NetworkIDs() []uuid.UUID {
	if b == nil {
		return nil
	}
	return append([]uuid.UUID(nil), b.networkIDs...)
}

// Their nodes report both trace methods missing: testnet credits without internal transfers, mainnet commits
// no block with transactions until one answers.
func (b *Bundle) TracelessNetworks() []uuid.UUID {
	if b == nil {
		return nil
	}
	var traceless []uuid.UUID
	for _, network := range b.networks {
		if network.source.TracesUnavailable() {
			traceless = append(traceless, network.id)
		}
	}
	return traceless
}

// The networks whose GasPriceOracle predeploy has code: their senders also pay an L1 data fee.
func (b *Bundle) OPStackNetworks() map[uuid.UUID]bool {
	if b == nil {
		return nil
	}
	networks := make(map[uuid.UUID]bool, len(b.networks))
	for _, network := range b.networks {
		if network.opStack {
			networks[network.id] = true
		}
	}
	return networks
}

func (b *Bundle) ActivationHook() walletallocation.ActivationHook {
	if !b.Ready() {
		return nil
	}
	return b.activation
}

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

// Named on the checkpoint, where readiness reads node waits, unless a step committed during the run (an elapsed time,
// so no clock is compared); the next committed step clears it.
func (b *Bundle) nameCutRun(ctx context.Context, blockchainID uuid.UUID, run time.Duration, reason string) error {
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), b.schedule.ScannerCleanupTimeout)
	defer cancel()
	if err := b.db.WithContext(write).Exec(`
		UPDATE chain_sync_checkpoints SET last_error = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE blockchain_id = ? AND stream = ? AND halted_at IS NULL AND last_error IS DISTINCT FROM ?
		   AND (last_successful_scan_at IS NULL OR
		        last_successful_scan_at < CURRENT_TIMESTAMP - ? * INTERVAL '1 microsecond')`,
		reason, blockchainID, chainevm.Stream, reason, run.Microseconds()).Error; err != nil {
		return fmt.Errorf("name the slow node on the checkpoint: %w", err)
	}
	return nil
}

// The status spelled out, so even a generic plan reads uq_chain_blocks_canonical_position. Bounds from scalar
// subqueries, never a joined checkpoint (PG-126): those PostgreSQL prices at a ninth of the network's blocks and scans
// them all.
func untraceablePassesQuery(blockchainID uuid.UUID) (string, []any) {
	return `
		SELECT (block.metadata->?)::text AS pass, (block.metadata->?)::text AS run
		  FROM chain_blocks AS block
		 WHERE block.blockchain_id = ? AND block.status = 'canonical' AND block.metadata->? IS NOT NULL
		   AND block.position >= (SELECT next_position - ? FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?)
		   AND block.position < (SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?)
		 ORDER BY block.position`,
		[]any{chainevm.UntraceablePassKey, chainevm.UntraceableRunKey, blockchainID, chainevm.UntraceablePassKey,
			chainevm.MaximumUntraceableRun, blockchainID, chainevm.Stream, blockchainID, chainevm.Stream}
}

// The passes fiatless evm-untraceable-pass left on the blocks a run's length behind the scanner's next, each on the
// block before the first it passes; a pass is read only for the block whose hash it names.
func untraceablePasses(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID) ([]*chainevm.UntraceablePass, error) {
	var stored []struct {
		Pass string  `gorm:"column:pass"`
		Run  *string `gorm:"column:run"`
	}
	query, args := untraceablePassesQuery(blockchainID)
	if err := db.WithContext(ctx).Raw(query, args...).Scan(&stored).Error; err != nil {
		return nil, fmt.Errorf("read the untraceable passes behind the scanner's next block: %w", err)
	}
	var passes []*chainevm.UntraceablePass
	for _, row := range stored {
		var pass chainevm.UntraceablePass
		var run []*chainevm.UntraceablePass
		if err := json.Unmarshal([]byte(row.Pass), &pass); err != nil {
			return nil, fmt.Errorf("decode an untraceable pass behind the scanner's next block: %w", err)
		}
		if row.Run != nil {
			if err := json.Unmarshal([]byte(*row.Run), &run); err != nil {
				return nil, fmt.Errorf("decode an untraceable run behind the scanner's next block: %w", err)
			}
		}
		passes = append(append(passes, &pass), run...)
	}
	return passes, nil
}

func (b *Bundle) Tasks() []tasks.Task {
	if !b.Ready() {
		return nil
	}
	out := make([]tasks.Task, 0, len(b.networks)*4+1)
	for _, configured := range b.networks {
		network := configured
		liveCycle := network.poll
		// The poll delay is for a scanner at the head; one stopped by its budget drains again at once.
		var behind atomic.Bool
		out = append(out, tasks.Task{
			Name: "canonical-evm-live-" + network.id.String(),
			// Runs never overlap (LimitModeReschedule), so a block slower than the poll still has the whole timeout.
			Timeout: b.schedule.ScannerDrainTimeout, CycleDelay: &liveCycle,
			Do: func(ctx context.Context) error {
				started := time.Now()
				passes, err := untraceablePasses(ctx, b.db, network.id)
				if err != nil {
					return err
				}
				network.source.PassUntraceable(passes...)
				result, err := scan.DrainWithin(ctx, network.scanner, b.schedule.LiveDrainMaxSteps, liveCycle)
				behind.Store(err == nil && result.StoppedShort())
				if errors.Is(err, scan.ErrWriteInterrupted) {
					return fmt.Errorf("network eip155:%d (see docs/runbooks/canonical-evm-runtime-provisioning.md "+
						"section 5A, \"A block slower to write than to read\"): %w", network.chainID, err)
				}
				// Its node was not asked: neither a clean cycle nor a failure, so a try fails once, not every cycle.
				if errors.Is(err, chainevm.ErrTraceBackedOff) {
					return fmt.Errorf("%w on network eip155:%d (see "+
						"docs/runbooks/canonical-evm-runtime-provisioning.md, \"A block its node cannot trace\"): %w",
						tasks.ErrBackingOff, network.chainID, err)
				}
				// The run's own deadline, not a shutdown: only then was the node too slow for it.
				cut := errors.Is(err, scan.ErrStepInterrupted)
				outOfTime := cut && errors.Is(ctx.Err(), context.DeadlineExceeded)
				var failure *scan.ReadFailure
				if errors.As(err, &failure) && failure.Reason == chainevm.NodeTraceFailed && (!cut || outOfTime) {
					again := "at the next cycle"
					if until := network.source.BackOffTrace(); !until.IsZero() {
						again = "from " + until.UTC().Format(time.RFC3339)
					}
					if !cut {
						return fmt.Errorf("the trace of the next block on network eip155:%d failed, and is asked "+
							"again %s (see docs/runbooks/canonical-evm-runtime-provisioning.md, \"A block its node "+
							"cannot trace\"): %w", network.chainID, again, err)
					}
					return errors.Join(fmt.Errorf("the trace of the next block on network eip155:%d did not finish "+
						"inside the live scanner's %s run, and is asked again %s (see "+
						"docs/runbooks/canonical-evm-runtime-provisioning.md, \"A block its node cannot trace\"): %w",
						network.chainID, b.schedule.ScannerDrainTimeout, again, err),
						b.nameCutRun(ctx, network.id, time.Since(started), chainevm.NodeTraceFailed))
				}
				if outOfTime {
					pace := ""
					if network.callBound > 0 {
						pace = fmt.Sprintf(", each well under %s to keep pace", network.callBound)
					}
					return errors.Join(fmt.Errorf("no block finished inside the live scanner's %s run on network "+
						"eip155:%d: its node must answer a block, its receipts and its trace together well inside "+
						"that%s (see docs/runbooks/canonical-evm-runtime-provisioning.md section 5A): %w",
						b.schedule.ScannerDrainTimeout, network.chainID, pace, err),
						b.nameCutRun(ctx, network.id, time.Since(started), chainevm.NodeSlowerThanRun))
				}
				return err
			},
			Again: behind.Load,
		})
		out = append(out, confirmationworker.DrainTask(
			"canonical-evm-confirmation-"+network.id.String(),
			b.schedule.ConfirmationTimeout, b.schedule.ConfirmationPollInterval,
			b.processor, network.id, chainevm.Stream, b.schedule.ConfirmationDrainMaxTransactions,
		))
		watchdogCycle := b.schedule.WatchdogPollInterval
		out = append(out, tasks.Task{
			Name:    "canonical-evm-watchdog-" + network.id.String(),
			Timeout: b.schedule.WatchdogTimeout, CycleDelay: &watchdogCycle,
			Do: func(ctx context.Context) error {
				_, err := network.watchdog.RunOnce(ctx)
				return err
			},
		})
		out = append(out, confirmationworker.CustodyTask(
			"canonical-evm-custody-evaluation-"+network.id.String(), b.processor, network.id))
	}
	historyCycle := b.historyWorker.Config().PollPeriod
	out = append(out, tasks.Task{
		Name: "canonical-evm-history-backfill", Timeout: b.historyTimeout,
		CycleDelay: &historyCycle, Do: func(ctx context.Context) error {
			// Not enroll-then-drain in sequence: one unenrollable wallet would starve every existing job.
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
		return Config{}, fmt.Errorf("%w: EVM_HISTORY_MAXIMUM_ATTEMPTS, the history maximum attempts, must be from 1 "+
			"to 1000: correct it and recreate the api with the new environment", ErrInvalidConfiguration)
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

func validateNetwork(network Network, schedulePoll time.Duration) error {
	trimmedProvider := strings.TrimSpace(network.NodeProvider)
	if network.BlockchainID == uuid.Nil || network.ChainID <= 0 ||
		trimmedProvider == "" || network.NodeProvider != trimmedProvider || len(network.NodeProvider) > 100 ||
		interfaceNil(network.Node) || interfaceNil(network.History) || interfaceNil(network.TerminalVerifier) {
		return fmt.Errorf("%w: canonical network identity, node, history provider, and terminal verifier are required", ErrInvalidConfiguration)
	}
	if network.TerminalVerifier.Name() == "" {
		return fmt.Errorf("%w: network %s terminal verifier has no name", ErrInvalidConfiguration, network.BlockchainID)
	}
	if network.PrefetchDepth < 0 || network.PrefetchDepth > runtimeconfig.MaximumLivePrefetchDepth {
		return fmt.Errorf("%w: network %s scanner prefetch depth must be 0..%d",
			ErrInvalidConfiguration, network.BlockchainID, runtimeconfig.MaximumLivePrefetchDepth)
	}
	// Longer than the schedule's would outrun the watchdog's stale-after bound.
	if network.ScannerPollInterval < 0 || network.ScannerPollInterval > schedulePoll {
		return fmt.Errorf("%w: network %s scanner poll interval must be 0..%s",
			ErrInvalidConfiguration, network.BlockchainID, schedulePoll)
	}
	if _, byHash := network.Node.(chainevm.TransactionRPC); !byHash {
		return fmt.Errorf(
			"%w: network %s node cannot answer eth_getTransactionByHash, which historical import requires",
			ErrInvalidConfiguration, network.BlockchainID,
		)
	}
	return nil
}

// The runtime stays all-or-nothing; this only tells a caller which network to leave out before retrying.
func networkFailure(blockchainID uuid.UUID, err error) error {
	return &scan.NetworkError{BlockchainID: blockchainID, Err: err}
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
