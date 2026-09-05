// Package runtime composes one chain's canonical ingestion — the live scanner,
// the confirmation worker and the checkpoint watchdog — over the chain-neutral
// machinery in chainsync/scan. Bitcoin, Solana, XRPL and Tron each supply a
// Spec and nothing else: which node to read, how to prove it serves the
// configured network, and how to load the decoder pinned to the activated
// allowlist revision. EVM keeps its own runtime (chainsync/evm/runtime): it
// serves many networks per process from database-held policy, which is a
// different shape.
//
// Enabled by default, and required: canonical ingestion is the only ingestion
// path a chain has, so the composition root (internal/app/chains,
// requireCanonical) refuses a deployment that turns it off rather than starting
// idle.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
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

// Config is the chain-neutral view of a chain's tuning knobs. Each chain keeps
// its own environment-tagged struct, with its own defaults, and converts to
// this one.
type Config struct {
	// Owner identifies this replica in the durable scanner lease.
	Owner string
	// RequiredConfirmations is the count-based policy seeded at provisioning.
	RequiredConfirmations int64
	// MaxReorgDepth bounds how far the scanner rewinds before halting for an
	// operator: a rewind within it is repaired quietly, one beyond it stops the
	// lane with reorg_depth_exceeded.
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

// validate enforces the relationships between knobs. Two of them can lose
// money or stall the cursor silently: a drain that outlives its own lease lets
// a second replica commit the same block, and a stale threshold below the poll
// interval makes the watchdog alarm constantly. A refusal names the variable
// the operator has to change, so env is the chain's variable prefix.
func (c Config) validate(env, label string) error {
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
	for _, knob := range []struct {
		name  string
		value time.Duration
	}{
		{"SCANNER_POLL_INTERVAL", c.ScannerPollInterval},
		{"SCANNER_DRAIN_TIMEOUT", c.ScannerDrainTimeout},
		{"SCANNER_LEASE_DURATION", c.ScannerLeaseDuration},
		{"SCANNER_STALE_AFTER", c.ScannerStaleAfter},
		{"CONFIRMATION_POLL_INTERVAL", c.ConfirmationPollInterval},
		{"CONFIRMATION_TIMEOUT", c.ConfirmationTimeout},
		{"WATCHDOG_POLL_INTERVAL", c.WatchdogPollInterval},
		{"WATCHDOG_TIMEOUT", c.WatchdogTimeout},
	} {
		if knob.value <= 0 {
			return fmt.Errorf("%s_%s must be positive", env, knob.name)
		}
	}
	if c.ScannerDrainTimeout >= c.ScannerLeaseDuration {
		return fmt.Errorf(
			"%s_SCANNER_DRAIN_TIMEOUT must be shorter than %s_SCANNER_LEASE_DURATION", env, env)
	}
	if c.ScannerStaleAfter <= c.ScannerPollInterval {
		return fmt.Errorf("%s_SCANNER_STALE_AFTER must exceed %s_SCANNER_POLL_INTERVAL", env, env)
	}
	if c.LiveDrainMaxSteps <= 0 || c.LiveDrainMaxSteps > 10_000 {
		return fmt.Errorf("%s_LIVE_DRAIN_MAX_STEPS must be between 1 and 10000", env)
	}
	if c.ConfirmationDrainMaxTransactions <= 0 || c.ConfirmationDrainMaxTransactions > 10_000 {
		return fmt.Errorf("%s_CONFIRMATION_DRAIN_MAX_TRANSACTIONS must be between 1 and 10000", env)
	}
	return nil
}

// Network is the single network a bundle serves. Tokens are not provisioned
// here: an asset becomes canonical through the admission path, which publishes
// a superseding allowlist revision the decoder is rebuilt from.
type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// Signer is the custody identity this network signs with, recorded once
	// and immutably in chain_signer_bindings. Nil means deposit-only: that
	// table is an inner join in withdrawal admission, so every withdrawal on
	// the network is then refused as "not admitted".
	Signer *provisioning.SignerBinding
	// SweepEnabled makes the native asset eligible for consolidation. The flag
	// has no other writer and every sweep claim query requires it, so leaving
	// it false means the sweep lane runs its schedule and selects nothing.
	SweepEnabled bool
}

// Assets is what a chain loads at Provision: the activated allowlist revision
// and the decoder pinned to it. A chain that runs its bounded history import
// inside the runtime (Tron) composes it here too, against the same decoder, so
// live and history can never parse a revision two ways.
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
	// Name is the lowercase chain name: it appears in task names and, upper
	// cased, as the prefix of the chain's environment variables. Label is the
	// display name errors use.
	Name  string
	Label string
	// Namespace is the CAIP-2 namespace; References are the CAIP-2 references
	// this runtime accepts.
	Namespace  string
	References []string
	// NativeDecimals is the native asset's scale, seeded at provisioning.
	NativeDecimals int
	// Stream is the durable cursor the live lane owns. It is persisted
	// checkpoint identity and must never change for a deployed network.
	Stream string
	// Provider records which kind of node produced a checkpoint.
	Provider string
	Source   scan.Source[O]
	// VerifyIdentity refuses a node that is not serving the configured
	// network. It runs before anything durable is written: the CAIP-2 identity
	// row is immutable, and a mainnet identity over testnet blocks credits
	// worthless coins as real deposits with no error anywhere.
	VerifyIdentity func(context.Context) error
	// LoadAssets loads the activated allowlist revision and builds the decoder
	// pinned to it. It runs after Seed, which is what creates the revision on a
	// fresh deployment.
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

// New composes the runtime. The scanner is deliberately not built here: its
// decoder comes from the activated allowlist revision, which on a fresh
// deployment does not exist until Provision seeds it.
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
	if err := config.validate(strings.ToUpper(spec.Name), spec.Label); err != nil {
		return nil, err
	}
	// Every chain here compares addresses exactly: base58check and bech32 are
	// case-significant, so folding either would produce a string no real
	// address equals and could collide two addresses onto one balance.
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

// Provision verifies the node, seeds the network's immutable canonical
// configuration and establishes the scanner's checkpoint. It must succeed
// before Tasks are scheduled; a runtime that has not provisioned contributes
// none. It is idempotent.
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
		// Names no network on purpose: it is written verbatim onto the native
		// asset's lifecycle row, and which network that is belongs to the
		// CAIP-2 identity row, verified above against the node.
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
// stalled cursor. An unprovisioned bundle contributes none, so a partially
// composed runtime can never half-run.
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
// history lane, so a deployment without one schedules nothing rather than
// polling an empty queue. It enrolls pre-cutover wallets as well as draining
// pages: without that half, every address that existed before the runtime was
// switched on would stay at history_sync_status = 'pending' — and out of
// consolidation — for the life of the deployment.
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
// wallet-allocation transaction. Nil when there is no history lane, which the
// composition root treats as "allocate wallets normally".
func (b *Bundle[O]) ActivationHook() walletallocation.ActivationHook {
	if !b.Ready() || b.history == nil || b.history.Activation == nil {
		return nil
	}
	return b.history.Activation
}
