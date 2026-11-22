// Package runtime composes one non-EVM chain's ingestion; EVM has its own, serving many networks.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/checkpointhealth"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrDisabled = errors.New("canonical ingestion runtime is disabled")

type Config struct {
	Owner                 string
	RequiredConfirmations int64
	// Deeper reorgs halt the scanner with reorg_depth_exceeded.
	MaxReorgDepth uint64
	// The family's settings for the two above, named when a bound refuses; empty where code fixes the value.
	ConfirmationsSetting, MaxReorgDepthSetting string

	ScannerPollInterval  time.Duration
	ScannerDrainTimeout  time.Duration
	ScannerLeaseDuration time.Duration
	ScannerStaleAfter    time.Duration
	LiveDrainMaxSteps    int
	// Zero disables the prefetch.
	LivePrefetchDepth int
	// A step below the last observed head reuses it this long (scan.Config.HeadsReuse); zero reads the node every step.
	LiveHeadsReuse time.Duration

	ConfirmationPollInterval         time.Duration
	ConfirmationTimeout              time.Duration
	ConfirmationDrainMaxTransactions int

	WatchdogPollInterval time.Duration
	WatchdogTimeout      time.Duration
}

func (c Config) validate(label string) error {
	if c.Owner == "" {
		return fmt.Errorf("canonical %s runtime requires a lease owner", label)
	}
	if len(c.Owner) > 255 {
		return fmt.Errorf("canonical %s lease owner exceeds 255 characters", label)
	}
	if c.RequiredConfirmations <= 0 || c.RequiredConfirmations > 10_000 {
		return fmt.Errorf("canonical %s confirmations must be between 1 and 10000%s", label,
			correctSetting(c.ConfirmationsSetting))
	}
	if c.MaxReorgDepth == 0 || c.MaxReorgDepth > 100_000 {
		return fmt.Errorf("canonical %s maximum reorg depth must be between 1 and 100000%s", label,
			correctSetting(c.MaxReorgDepthSetting))
	}
	if c.LivePrefetchDepth < 0 || c.LivePrefetchDepth > MaximumLivePrefetchDepth {
		return fmt.Errorf("canonical %s live prefetch depth must be between 0 and %d", label, MaximumLivePrefetchDepth)
	}
	return nil
}

// Named, never quoted: a value refused for its size may be a key pasted by mistake.
func correctSetting(setting string) string {
	if setting == "" {
		return ""
	}
	return ": correct " + setting + " and recreate the api with the new environment"
}

// Each prefetched block is a rate-limited request, and a block fetched before a reorg deepens it.
const MaximumLivePrefetchDepth = 64

// What a step's read keeps of a family whose source names no foreground budget, until its protocol-maximum read is
// measured under one.
const DefaultForegroundBudget = 1 << 20

// A source that names its foreground budget: what a step's read of one block keeps, and the code past it.
type foregroundBudgeted interface {
	ForegroundBudget() (weight int, refusal string)
}

type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// nil means deposit-only: withdrawal admission inner-joins chain_signer_bindings.
	Signer            *provisioning.SignerBinding
	SweepEnabled      bool
	OperatorOwnsSweep bool
}

type Assets[O any] struct {
	Revision int64
	Decoder  scan.Decoder[O]
	History  *History
}

type Spec[O any] struct {
	Name           string
	Label          string
	Namespace      string
	References     []string
	NativeDecimals int
	// Persisted checkpoint identity: never change it on a deployed network.
	Stream   string
	Provider string
	Source   scan.Source[O]
	// Runs before any write: the CAIP-2 identity row is immutable.
	VerifyIdentity func(context.Context) error
	// Runs after Seed, which creates the revision on a fresh deployment.
	LoadAssets func(context.Context) (Assets[O], error)
	Preflight  scan.ProvisionPreflight
	// The checkpoint's last_error once a run finishes no block, its read cut at the lease; empty names nothing.
	SlowerThanLease string
	// scan.Config.FollowsParent: the family's check of each block against its parent; nil checks nothing.
	FollowsParent func(parent json.RawMessage, child scan.BlockHeader) error
}

type Bundle[O any] struct {
	db          *gorm.DB
	spec        Spec[O]
	network     Network
	config      Config
	writer      *canonical.Writer
	processor   *confirmationworker.Processor
	scanner     *scan.Scanner[O]
	watchdog    *checkpointhealth.Watchdog
	provisioned bool

	// mu guards history, which reloadAssets replaces between history ticks.
	mu      sync.RWMutex
	history *History
}

// The scanner is built in Provision, once its allowlist revision exists.
func New[O any](db *gorm.DB, spec Spec[O], network Network, config Config) (*Bundle[O], error) {
	if db == nil {
		return nil, fmt.Errorf("canonical %s runtime requires a database", spec.Label)
	}
	if network.BlockchainID == uuid.Nil {
		return nil, fmt.Errorf("canonical %s runtime requires a blockchain ID", spec.Label)
	}
	if !slices.Contains(spec.References, network.Reference) {
		return nil, fmt.Errorf(
			"canonical %s runtime does not recognise network reference %q", spec.Label, network.Reference)
	}
	if err := config.validate(spec.Label); err != nil {
		return nil, err
	}
	// base58check and bech32 are case-significant, so addresses compare exactly.
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(network.BlockchainID, canonical.AddressExact))
	if err != nil {
		return nil, fmt.Errorf("compose %s canonical writer: %w", spec.Label, err)
	}
	processor, err := confirmationworker.NewProcessor(db, config.Owner)
	if err != nil {
		return nil, fmt.Errorf("compose %s confirmation processor: %w", spec.Label, err)
	}
	processor.FollowReorgsTo(config.MaxReorgDepth)
	return &Bundle[O]{
		db: db, spec: spec, network: network, config: config,
		writer: writer, processor: processor,
	}, nil
}

func (b *Bundle[O]) Provision(ctx context.Context) error {
	if b == nil {
		return ErrDisabled
	}
	readCtx, cancel := context.WithTimeout(ctx, scan.ProvisionReadTimeout)
	err := b.spec.VerifyIdentity(readCtx)
	cancel()
	if err != nil {
		return err
	}
	if err := provisioning.Seed(ctx, b.db, []provisioning.Network{{
		BlockchainID: b.network.BlockchainID,
		Namespace:    b.spec.Namespace, Reference: b.network.Reference,
		NativeDecimals: b.spec.NativeDecimals, RequiredConfirmations: b.config.RequiredConfirmations,
		ProvisioningReason: "canonical " + b.spec.Label + " provisioning",
		VerificationSource: "provisioning:" + b.spec.Name,
		Signer:             b.network.Signer, SweepEnabled: b.network.SweepEnabled,
		OperatorOwnsSweep: b.network.OperatorOwnsSweep,
	}}, b.config.Owner); err != nil {
		return fmt.Errorf("provision canonical %s configuration: %w", b.spec.Label, err)
	}
	assets, err := b.spec.LoadAssets(ctx)
	if err != nil {
		return err
	}
	// The default is refused as the family's own node_response_too_large code.
	budget, refusal := DefaultForegroundBudget, b.spec.Name+"_node_response_too_large"
	if named, ok := b.spec.Source.(foregroundBudgeted); ok {
		budget, refusal = named.ForegroundBudget()
	}
	scanner, err := scan.NewScanner[O](b.db, headMarked[O]{b.spec.Source}, assets.Decoder, b.writer, scan.Config{
		Stream:       b.spec.Stream,
		BlockchainID: b.network.BlockchainID, AllowlistRevision: assets.Revision,
		Owner: b.config.Owner, Provider: b.spec.Provider,
		LeaseDuration: b.config.ScannerLeaseDuration,
		MaxReorgDepth: b.config.MaxReorgDepth,
		// The confirmation worker owns reorg posting reversal.
		ReorgProjector:  b.processor,
		PrefetchDepth:   b.config.LivePrefetchDepth,
		HeadsReuse:      b.config.LiveHeadsReuse,
		ReadWithinLease: true,
		FollowsParent:   b.spec.FollowsParent,

		ForegroundBudget: budget, ForegroundRefusal: refusal,
	})
	if err != nil {
		return fmt.Errorf("compose canonical %s scanner: %w", b.spec.Label, err)
	}
	// Follows console admissions live instead of failing every tick until a restart.
	scanner.SetReloader(b.reloadAssets)
	watchdog, err := checkpointhealth.NewWatchdog(
		b.db, b.network.BlockchainID, b.spec.Stream, b.config.ScannerStaleAfter)
	if err != nil {
		return fmt.Errorf("compose canonical %s checkpoint watchdog: %w", b.spec.Label, err)
	}
	if b.spec.Preflight != nil {
		_, err = scan.ProvisionAllWithPreflight(ctx, b.spec.Preflight, scanner)
	} else {
		_, err = scan.ProvisionAll(ctx, scanner)
	}
	if err != nil {
		return fmt.Errorf("provision canonical %s checkpoint: %w", b.spec.Label, err)
	}
	b.scanner, b.watchdog = scanner, watchdog
	b.mu.Lock()
	b.history = assets.History
	b.mu.Unlock()
	b.provisioned = true
	return nil
}

// Any revision but the checkpoint's means a publish raced: retry next tick, never decode with it.
// The history lane is rebuilt on the same decoder.
func (b *Bundle[O]) reloadAssets(ctx context.Context, revision int64) (scan.Decoder[O], error) {
	assets, err := b.spec.LoadAssets(ctx)
	if err != nil {
		return nil, err
	}
	if assets.Revision != revision {
		return nil, fmt.Errorf(
			"canonical %s loader read allowlist revision %d, the checkpoint adopted %d",
			b.spec.Label, assets.Revision, revision)
	}
	if assets.Decoder == nil {
		return nil, fmt.Errorf("canonical %s loader composed no decoder for revision %d", b.spec.Label, revision)
	}
	b.mu.Lock()
	b.history = assets.History
	b.mu.Unlock()
	return assets.Decoder, nil
}

func (b *Bundle[O]) currentHistory() *History {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.history
}

func (b *Bundle[O]) Revision() int64 {
	if !b.Ready() || b.scanner == nil {
		return 0
	}
	return b.scanner.Revision()
}

func (b *Bundle[O]) Ready() bool { return b != nil && b.provisioned }

func (b *Bundle[O]) NetworkID() uuid.UUID {
	if b == nil {
		return uuid.Nil
	}
	return b.network.BlockchainID
}

func (b *Bundle[O]) Tasks() []tasks.Task {
	if !b.Ready() {
		return nil
	}
	liveCycle := b.config.ScannerPollInterval
	watchdogCycle := b.config.WatchdogPollInterval
	networkID := b.network.BlockchainID
	prefix := "canonical-" + b.spec.Name + "-"
	return []tasks.Task{
		{
			Name:    prefix + "live-" + networkID.String(),
			Timeout: b.config.ScannerDrainTimeout, CycleDelay: &liveCycle,
			Do: func(ctx context.Context) error {
				started := time.Now()
				_, err := scan.Drain(ctx, b.scanner, b.config.LiveDrainMaxSteps)
				// Cut by its own time, not a shutdown, a write or a head read: the node did not deliver the block in time.
				var head headRead
				if b.spec.SlowerThanLease != "" && errors.Is(err, scan.ErrStepInterrupted) &&
					errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded) &&
					!errors.Is(err, scan.ErrWriteInterrupted) && !errors.Is(err, scan.ErrLeaseLost) &&
					!errors.As(err, &head) {
					return errors.Join(fmt.Errorf("%s: no block finished inside the live scanner's %s lease, so "+
						"its node cannot deliver the next block in time; the scanner reads it again every cycle "+
						"(docs/runbooks/lane-backlog-alerts.md, ScannerBehindHead): %w",
						b.spec.SlowerThanLease, b.config.ScannerLeaseDuration, err),
						b.nameSlowerThanLease(ctx, time.Since(started)))
				}
				return err
			},
		},
		confirmationworker.DrainTask(prefix+"confirmation-"+networkID.String(),
			b.config.ConfirmationTimeout, b.config.ConfirmationPollInterval,
			b.processor, networkID, b.spec.Stream, b.config.ConfirmationDrainMaxTransactions),
		{
			Name:    prefix + "watchdog-" + networkID.String(),
			Timeout: b.config.WatchdogTimeout, CycleDelay: &watchdogCycle,
			Do: func(ctx context.Context) error {
				_, err := b.watchdog.RunOnce(ctx)
				return err
			},
		},
		confirmationworker.CustodyTask(prefix+"custody-evaluation-"+networkID.String(), b.processor, networkID),
	}
}

// A cut step marks nothing (scan.Scanner.fail), so the wait is named here; a step that succeeds clears it. Only on a
// checkpoint the cut step left as it was: no other name on it, no replica holding it since.
func (b *Bundle[O]) nameSlowerThanLease(ctx context.Context, run time.Duration) error {
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := b.db.WithContext(write).Exec(`
		UPDATE chain_sync_checkpoints SET last_error = ?, updated_at = CURRENT_TIMESTAMP
		 WHERE blockchain_id = ? AND stream = ? AND halted_at IS NULL AND last_error IS NULL AND lease_owner IS NULL
		   AND (last_successful_scan_at IS NULL OR
		        last_successful_scan_at < CURRENT_TIMESTAMP - ? * INTERVAL '1 microsecond')`,
		b.spec.SlowerThanLease, b.network.BlockchainID, b.spec.Stream, run.Microseconds()).Error; err != nil {
		return fmt.Errorf("name the slow node on the checkpoint: %w", err)
	}
	return nil
}

// Also enrolls pre-cutover wallets, or every older address would stay 'pending' forever.
func (b *Bundle[O]) HistoryTask() *tasks.Task {
	composed := b.currentHistory()
	if !b.Ready() || composed == nil || composed.Worker == nil || composed.Activation == nil {
		return nil
	}
	cycle := composed.Worker.Config().PollPeriod
	networks := []uuid.UUID{b.network.BlockchainID}
	return &tasks.Task{
		Name:       "canonical-" + b.spec.Name + "-history-" + b.network.BlockchainID.String(),
		Timeout:    composed.TaskTimeout,
		CycleDelay: &cycle,
		// Read every tick, not captured: an adoption rebuilds the lane.
		Do: func(ctx context.Context) error {
			history := b.currentHistory()
			if history == nil || history.Worker == nil || history.Activation == nil {
				return nil
			}
			return history.Drain(ctx, b.db, networks)
		},
	}
}

// The enqueuer is a plan, not a decoder, so the one composed at startup survives adoptions.
func (b *Bundle[O]) ActivationHook() walletallocation.ActivationHook {
	history := b.currentHistory()
	if !b.Ready() || history == nil || history.Activation == nil {
		return nil
	}
	return history.Activation
}

// A failed read of the head, or of a header on a reorg walk: a step cut there was not reading its block.
type headRead struct{ error }

func (e headRead) Unwrap() error { return e.error }

// The family's source, its head and header reads marked.
type headMarked[O any] struct{ scan.Source[O] }

func (s headMarked[O]) Heads(ctx context.Context) (scan.Heads, error) {
	heads, err := s.Source.Heads(ctx)
	if err != nil {
		return heads, headRead{err}
	}
	return heads, nil
}

func (s headMarked[O]) Header(ctx context.Context, position uint64) (scan.BlockHeader, error) {
	header, err := s.Source.Header(ctx, position)
	if err != nil {
		return header, headRead{err}
	}
	return header, nil
}
