// Package runtime composes one chain's canonical ingestion (live scanner,
// confirmation worker, checkpoint watchdog) over chainsync/scan. Bitcoin,
// Solana, XRPL and Tron each supply a Spec: which node to read, how to prove
// it serves the configured network, and how to load the pinned decoder. EVM
// keeps its own runtime because it serves many networks per process.
//
// Canonical ingestion is the only ingestion path, so the composition root
// refuses a deployment that turns it off.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/checkpointhealth"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/historybackfill"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrDisabled is what Provision returns on a nil bundle, which is what a
// chain's New returns when its runtime is switched off.
var ErrDisabled = errors.New("canonical ingestion runtime is disabled")

// Config is the chain-neutral view of a chain's runtime bounds.
type Config struct {
	// Owner identifies this replica in the durable scanner lease.
	Owner string
	// RequiredConfirmations is the count-based policy seeded at provisioning.
	RequiredConfirmations int64
	// MaxReorgDepth bounds how far the scanner rewinds before halting with
	// reorg_depth_exceeded.
	MaxReorgDepth uint64

	ScannerPollInterval  time.Duration
	ScannerDrainTimeout  time.Duration
	ScannerLeaseDuration time.Duration
	ScannerStaleAfter    time.Duration
	LiveDrainMaxSteps    int

	ConfirmationPollInterval         time.Duration
	ConfirmationTimeout              time.Duration
	ConfirmationDrainMaxTransactions int

	WatchdogPollInterval time.Duration
	WatchdogTimeout      time.Duration
}

// validate enforces the bounds on the deployment-owned values; the schedule
// is fixed by each chain's runtime package.
func (c Config) validate(label string) error {
	if c.Owner == "" {
		return fmt.Errorf("canonical %s runtime requires a lease owner", label)
	}
	if len(c.Owner) > 255 {
		return fmt.Errorf("canonical %s lease owner exceeds 255 characters", label)
	}
	if c.RequiredConfirmations <= 0 || c.RequiredConfirmations > 10_000 {
		return fmt.Errorf("canonical %s confirmations must be between 1 and 10000", label)
	}
	if c.MaxReorgDepth == 0 || c.MaxReorgDepth > 100_000 {
		return fmt.Errorf("canonical %s maximum reorg depth must be between 1 and 100000", label)
	}
	return nil
}

// Network is the single network a bundle serves. Tokens become canonical
// through the admission path, not here.
type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// Signer is the custody identity recorded immutably in
	// chain_signer_bindings. Nil means deposit-only: withdrawal admission
	// inner-joins that table.
	Signer *provisioning.SignerBinding
	// SweepEnabled makes the native asset eligible for consolidation; the flag
	// has no other writer.
	SweepEnabled bool
}

// Assets is what a chain loads at Provision: the activated allowlist revision,
// the decoder pinned to it, and any history lane composed against that same
// decoder.
type Assets[O any] struct {
	Revision int64
	Decoder  scan.Decoder[O]
	History  *History
}

// History is a composed bounded history lane.
type History struct {
	Worker          *historybackfill.Worker
	Activation      *historybackfill.ActivationEnqueuer
	TaskTimeout     time.Duration
	EnrollmentLimit int
}

// Spec is everything chain-specific about one runtime.
type Spec[O any] struct {
	// Name is the lowercase chain name used in task names; Label is the
	// display name errors use.
	Name  string
	Label string
	// Namespace is the CAIP-2 namespace; References are the accepted CAIP-2
	// references.
	Namespace  string
	References []string
	// NativeDecimals is the native asset's scale, seeded at provisioning.
	NativeDecimals int
	// Stream is the durable cursor the live lane owns and must never change
	// for a deployed network.
	Stream string
	// Provider records which kind of node produced a checkpoint.
	Provider string
	Source   scan.Source[O]
	// VerifyIdentity refuses a node not serving the configured network. It
	// runs before anything durable is written: the CAIP-2 identity row is
	// immutable, and a mainnet identity over testnet blocks credits worthless
	// coins as real deposits.
	VerifyIdentity func(context.Context) error
	// LoadAssets builds the decoder pinned to the activated revision; it runs
	// after Seed, which creates the revision on a fresh deployment.
	LoadAssets func(context.Context) (Assets[O], error)
	// Preflight, when set, is the provisioning admission gate run with the
	// exact boundary about to be persisted (Bitcoin's prevout check).
	Preflight scan.ProvisionPreflight
}

// Bundle is immutable after construction.
type Bundle[O any] struct {
	db          *gorm.DB
	spec        Spec[O]
	network     Network
	config      Config
	writer      *canonical.Writer
	processor   *confirmationworker.Processor
	scanner     *scan.Scanner[O]
	watchdog    *checkpointhealth.Watchdog
	history     *History
	provisioned bool
}

// New composes the runtime. The scanner is built in Provision, once the
// allowlist revision its decoder is pinned to exists.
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
	return &Bundle[O]{
		db: db, spec: spec, network: network, config: config,
		writer: writer, processor: processor,
	}, nil
}

// Provision verifies the node, seeds the network's canonical configuration
// and establishes the scanner's checkpoint. Idempotent; Tasks are empty until
// it succeeds.
func (b *Bundle[O]) Provision(ctx context.Context) error {
	if b == nil {
		return ErrDisabled
	}
	if err := b.spec.VerifyIdentity(ctx); err != nil {
		return err
	}
	if err := provisioning.Seed(ctx, b.db, []provisioning.Network{{
		BlockchainID: b.network.BlockchainID,
		Namespace:    b.spec.Namespace, Reference: b.network.Reference,
		NativeDecimals: b.spec.NativeDecimals, RequiredConfirmations: b.config.RequiredConfirmations,
		ProvisioningReason: "canonical " + b.spec.Label + " provisioning",
		// Names no network: which network belongs to the CAIP-2 identity row.
		VerificationSource: "provisioning:" + b.spec.Name,
		Signer:             b.network.Signer, SweepEnabled: b.network.SweepEnabled,
	}}, b.config.Owner); err != nil {
		return fmt.Errorf("provision canonical %s configuration: %w", b.spec.Label, err)
	}
	assets, err := b.spec.LoadAssets(ctx)
	if err != nil {
		return err
	}
	scanner, err := scan.NewScanner[O](b.db, b.spec.Source, assets.Decoder, b.writer, scan.Config{
		Stream:       b.spec.Stream,
		BlockchainID: b.network.BlockchainID, AllowlistRevision: assets.Revision,
		Owner: b.config.Owner, Provider: b.spec.Provider,
		LeaseDuration: b.config.ScannerLeaseDuration,
		MaxReorgDepth: b.config.MaxReorgDepth,
		// The confirmation worker owns reorg posting reversal.
		ReorgProjector: b.processor,
	})
	if err != nil {
		return fmt.Errorf("compose canonical %s scanner: %w", b.spec.Label, err)
	}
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
	b.scanner, b.watchdog, b.history = scanner, watchdog, assets.History
	b.provisioned = true
	return nil
}

// Ready reports whether the runtime has provisioned and may contribute tasks.
func (b *Bundle[O]) Ready() bool { return b != nil && b.provisioned }

// NetworkID is the blockchain this runtime serves.
func (b *Bundle[O]) NetworkID() uuid.UUID {
	if b == nil {
		return uuid.Nil
	}
	return b.network.BlockchainID
}

// Tasks returns the three durable loops: ingest, confirm, and watch for a
// stalled cursor. An unprovisioned bundle contributes none.
func (b *Bundle[O]) Tasks() []tasks.Task {
	if !b.Ready() {
		return nil
	}
	liveCycle := b.config.ScannerPollInterval
	confirmationCycle := b.config.ConfirmationPollInterval
	watchdogCycle := b.config.WatchdogPollInterval
	networkID := b.network.BlockchainID
	prefix := "canonical-" + b.spec.Name + "-"
	return []tasks.Task{
		{
			Name:    prefix + "live-" + networkID.String(),
			Timeout: b.config.ScannerDrainTimeout, CycleDelay: &liveCycle,
			Do: func(ctx context.Context) error {
				_, err := scan.Drain(ctx, b.scanner, b.config.LiveDrainMaxSteps)
				return err
			},
		},
		{
			Name:    prefix + "confirmation-" + networkID.String(),
			Timeout: b.config.ConfirmationTimeout, CycleDelay: &confirmationCycle,
			Do: func(ctx context.Context) error {
				_, err := confirmationworker.Drain(
					ctx, b.processor, networkID, b.spec.Stream,
					b.config.ConfirmationDrainMaxTransactions,
				)
				return err
			},
		},
		{
			Name:    prefix + "watchdog-" + networkID.String(),
			Timeout: b.config.WatchdogTimeout, CycleDelay: &watchdogCycle,
			Do: func(ctx context.Context) error {
				_, err := b.watchdog.RunOnce(ctx)
				return err
			},
		},
	}
}

// HistoryTask is the bounded import loop, or nil when the chain composed no
// history lane. It enrolls pre-cutover wallets as well as draining pages, or
// every address that predates the runtime would stay 'pending' forever.
func (b *Bundle[O]) HistoryTask() *tasks.Task {
	if !b.Ready() || b.history == nil || b.history.Worker == nil || b.history.Activation == nil {
		return nil
	}
	history := b.history
	cycle := history.Worker.Config().PollPeriod
	networks := []uuid.UUID{b.network.BlockchainID}
	return &tasks.Task{
		Name:       "canonical-" + b.spec.Name + "-history-" + b.network.BlockchainID.String(),
		Timeout:    history.TaskTimeout,
		CycleDelay: &cycle,
		Do: func(ctx context.Context) error {
			return historybackfill.DrainWithEnrollment(
				ctx, b.db, history.Activation, history.Worker, networks, history.EnrollmentLimit)
		},
	}
}

// ActivationHook freezes H and enqueues an H-bounded history job inside the
// wallet-allocation transaction; nil when there is no history lane.
func (b *Bundle[O]) ActivationHook() walletallocation.ActivationHook {
	if !b.Ready() || b.history == nil || b.history.Activation == nil {
		return nil
	}
	return b.history.Activation
}
