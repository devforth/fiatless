// Package runtime composes Solana's canonical ingestion: the live scanner, the
// confirmation worker and the checkpoint watchdog, over the chain-neutral
// machinery in chainsync/scan.
//
// It is deliberately small. Everything durable — the lease, the cursor, reorg
// rewind, the checkpoint advance, the advance past an empty slot, confirmation
// progress, the health watchdog — is shared with EVM and Tron. What lives here
// is only Solana's composition: which node to read, which stream to own, and
// how often to poll.
//
// Disabled by default. A deployment opts in explicitly, and the bundle refuses
// to start rather than run partially configured.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/checkpointhealth"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/solana"
	"fiatless/internal/chainsync/solana/live"
	"fiatless/internal/chainsync/solana/runtimeassets"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/tasks"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Solana's CAIP-2 references are the first 32 characters of each cluster's
// genesis hash, per CAIP-30. They are truncated because the CAIP-2 reference
// field is capped at 32 characters, which is also the database CHECK the
// provisioning seeder mirrors.
const (
	MainnetReference = "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp"
	DevnetReference  = "EtWTRABZaYq6iMfeYKouRu166VU2xqa1"
	TestnetReference = "4uhcVJyU9pJkvQyS88uRDiswHXSCkY3z"

	// Namespace is Solana's CAIP-2 namespace.
	Namespace = "solana"

	// NativeDecimals is SOL's scale: 1 SOL is 1_000_000_000 lamports. The
	// decoder pins the same constant and refuses any other value, so a
	// misprovisioned network fails at startup instead of crediting 1000x.
	NativeDecimals = 9

	provisioningReason = "canonical Solana provisioning"
	// Deliberately names no cluster. This string is written verbatim onto the
	// native asset's lifecycle row for whichever cluster is provisioned, so a
	// value like "solana-devnet" would record devnet provenance on a mainnet
	// asset. Which cluster it is belongs to the CAIP-2 identity row, which
	// records it correctly and is now verified against the node's genesis hash.
	verificationSource = "provisioning:solana"
)

// Config is every bounded knob this runtime exposes. Zero values take the
// defaults below, and every relationship between them is validated once at
// construction so a misconfigured deployment fails at startup rather than
// mid-slot.
//
// The scanner timings are nothing like EVM's or Tron's, and the reason is that
// Solana positions are SLOTS, not blocks. A slot arrives every ~400ms whether
// or not its leader produced anything, so this lane must durably consume ~2.5
// positions per second just to hold station, and one delivery per position is
// the shared scanner's contract.
type Config struct {
	// Enabled gates the whole runtime. Default ON: it is the only ingestion
	// path this chain has, so a deployment that turns it off records nothing
	// while appearing healthy — which is why the composition root refuses it
	// (see requireCanonical) rather than starting idle.
	Enabled bool `env:"SOLANA_CANONICAL_ENABLED, default=true"`
	// Owner identifies this replica in the durable scanner lease.
	Owner string `env:"SOLANA_CANONICAL_OWNER"`
	// RequiredConfirmations is the count-based policy seeded at provisioning,
	// and one is the honest value for this runtime.
	//
	// The source reads at the `finalized` commitment and this runtime never
	// downgrades that, so a slot is only ever ingested after a supermajority of
	// stake has rooted it. Solana has no deeper tag to wait for: rolling back a
	// rooted slot is a consensus failure, not a reorg, and no confirmation count
	// survives one. Requiring N slots on top would therefore buy no additional
	// safety and cost ~400ms of deposit latency each.
	//
	// One means "the scanner has durably processed the transaction's own slot",
	// because the inclusion position counts as confirmation one.
	RequiredConfirmations int64 `env:"SOLANA_CANONICAL_CONFIRMATIONS, default=1"`
	// MaxReorgDepth bounds how far the scanner will rewind before halting for an
	// operator. Reading at finalized, any fork at all is already an incident, so
	// this is small on purpose: a deep rewind here would be reversing money the
	// cluster said was rooted, which needs a human.
	MaxReorgDepth uint64 `env:"SOLANA_CANONICAL_MAX_REORG_DEPTH, default=32"`

	// ScannerPollInterval is the delay between drains, not between slots. The
	// drain below consumes an entire backlog per invocation, so polling faster
	// than a slot would only spend RPC calls on no-work results.
	ScannerPollInterval time.Duration `env:"SOLANA_SCANNER_POLL_INTERVAL, default=1s"`
	ScannerDrainTimeout time.Duration `env:"SOLANA_SCANNER_DRAIN_TIMEOUT, default=45s"`
	// ScannerLeaseDuration must outlive a full drain; see validate.
	ScannerLeaseDuration time.Duration `env:"SOLANA_SCANNER_LEASE_DURATION, default=90s"`
	ScannerStaleAfter    time.Duration `env:"SOLANA_SCANNER_STALE_AFTER, default=3m"`
	// LiveDrainMaxSteps is an order of magnitude above the EVM and Tron default
	// of 25, and that is the point.
	//
	// Each step is one slot, and every step costs a lease claim, a Heads() read
	// and a getBlock — call it ~150ms against a real provider. At 25 steps a
	// cycle the lane would sustain roughly 25 slots per 4.75s, under two times
	// real time, so a ten-minute outage (1500 slots) would take ten more minutes
	// to work off and any sustained provider slowness would never catch up at
	// all. 250 steps makes the drain TIMEOUT the binding constraint instead of
	// the step count, which is what removes the per-batch poll sleep from the
	// catch-up path.
	LiveDrainMaxSteps int `env:"SOLANA_LIVE_DRAIN_MAX_STEPS, default=250"`

	ConfirmationPollInterval time.Duration `env:"SOLANA_CONFIRMATION_POLL_INTERVAL, default=2s"`
	ConfirmationTimeout      time.Duration `env:"SOLANA_CONFIRMATION_TIMEOUT, default=60s"`
	// Solana packs far more transactions into a slot than any other chain here,
	// so this budget is correspondingly larger.
	ConfirmationDrainMaxTransactions int `env:"SOLANA_CONFIRMATION_DRAIN_MAX_TRANSACTIONS, default=1000"`

	WatchdogPollInterval time.Duration `env:"SOLANA_WATCHDOG_POLL_INTERVAL, default=30s"`
	WatchdogTimeout      time.Duration `env:"SOLANA_WATCHDOG_TIMEOUT, default=30s"`
}

// NodeRPC is everything this runtime needs from a Solana node: the scanner's
// three read methods plus the one startup-only question the scanner never asks.
//
// getGenesisHash is deliberately NOT on solana.RPC. The Source only ever reads
// forward from a cursor, so widening its interface would make every fake in that
// package implement a method it has no use for. Requiring the pair here instead
// is compile-time proof that no bundle can exist without the ability to prove
// which cluster its node is on — a runtime type assertion would leave a
// fail-closed branch that only a test ever reaches.
type NodeRPC interface {
	solana.RPC
	GetGenesisHash(ctx context.Context) (solanago.Hash, error)
}

// Network is the single Solana cluster this runtime serves. SPL assets are not
// provisioned here: like EVM and Tron, a token becomes canonical through the
// asset admission path, which publishes a superseding allowlist revision. The
// decoder already understands SPL and starts emitting those events as soon as an
// asset is admitted.
type Network struct {
	BlockchainID uuid.UUID
	Reference    string

	// Signer is the custody identity this network signs with, recorded once and
	// immutably in chain_signer_bindings. Optional, and nil means deposit-only:
	// that table is an inner join in withdrawal admission, so without it every
	// withdrawal on this network is refused as "not admitted" — the same error
	// an allowlist miss produces.
	Signer *provisioning.SignerBinding
	// SweepEnabled makes the native asset eligible for consolidation. The flag
	// has no other writer, and every sweep claim query requires it, so leaving
	// it false means the lane runs its full schedule and selects nothing.
	SweepEnabled bool
}

// Bundle is immutable after construction.
type Bundle struct {
	db      *gorm.DB
	network Network
	// rpc is retained past construction for the genesis check in Provision. The
	// source alone cannot answer it: it only ever reads forward from a cursor.
	rpc          NodeRPC
	source       live.Source
	writer       live.Writer
	scanner      *live.Scanner
	watchdog     *checkpointhealth.Watchdog
	processor    *confirmationworker.Processor
	config       Config
	provisioned  bool
	requiredConf int64
}

var (
	ErrDisabled = errors.New("canonical Solana runtime is disabled")
	// ErrNetworkMismatch means the node is serving a different Solana cluster
	// than this runtime is configured for. Nothing downstream can detect that on
	// its own: devnet slots ingested under a mainnet identity produce deposits
	// that look exactly like real ones.
	ErrNetworkMismatch = errors.New("Solana node serves a different cluster")
)

// New composes the runtime. It returns (nil, nil) when the runtime is disabled,
// which is the ordinary case for a deployment that does not run Solana.
func New(db *gorm.DB, rpc NodeRPC, network Network, config Config) (*Bundle, error) {
	if !config.Enabled {
		return nil, nil
	}
	if db == nil || rpc == nil {
		return nil, errors.New("canonical Solana runtime requires a database and a node RPC")
	}
	if network.BlockchainID == uuid.Nil {
		return nil, errors.New("canonical Solana runtime requires a blockchain ID")
	}
	switch network.Reference {
	case MainnetReference, DevnetReference, TestnetReference:
	default:
		return nil, fmt.Errorf(
			"canonical Solana runtime does not recognise network reference %q", network.Reference)
	}
	if err := validate(&config); err != nil {
		return nil, err
	}

	// The zero config is deliberate: it leaves the source at the `finalized`
	// commitment. Commitment is not exposed as a knob because lowering it to
	// `confirmed` would silently weaken every deposit on the chain while the
	// count-based policy above still said one confirmation was enough.
	source, err := solana.NewRPCSource(rpc, solana.RPCSourceConfig{})
	if err != nil {
		return nil, fmt.Errorf("compose Solana source: %w", err)
	}
	// Solana addresses are case-sensitive base58, so the canonical writer must
	// compare them exactly. Folding case here would let two distinct addresses
	// collide onto one balance.
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(network.BlockchainID, canonical.AddressExact))
	if err != nil {
		return nil, fmt.Errorf("compose Solana canonical writer: %w", err)
	}
	processor, err := confirmationworker.NewProcessor(db, config.Owner)
	if err != nil {
		return nil, fmt.Errorf("compose Solana confirmation processor: %w", err)
	}

	// The scanner is deliberately not built here. Its decoder comes from the
	// activated allowlist revision, and on a fresh deployment that revision does
	// not exist until Provision seeds it.
	return &Bundle{
		db: db, network: network, rpc: rpc, source: source, writer: writer,
		processor: processor, config: config,
		requiredConf: config.RequiredConfirmations,
	}, nil
}

// verifyGenesis refuses a node that is not serving this runtime's cluster.
//
// The CAIP-2 reference IS the first 32 characters of the base58 genesis hash, so
// the node proves its own identity in one call against a value this package
// already holds — no lookup table that can drift.
//
// Nothing else on the path checks. A mainnet-configured deployment pointed at
// devnet — a copy-pasted SOLANA_RPC_URL, or a provider endpoint that changed —
// would provision a mainnet CAIP-2 identity, ingest devnet slots into it, and
// credit worthless SOL as real deposits. No error anywhere in that sequence, and
// the identity row is immutable once written.
func (b *Bundle) verifyGenesis(ctx context.Context) error {
	hash, err := b.rpc.GetGenesisHash(ctx)
	if err != nil {
		return fmt.Errorf("read Solana genesis hash: %w", err)
	}
	if !strings.HasPrefix(hash.String(), b.network.Reference) {
		return fmt.Errorf("%w: node genesis %s, this runtime serves %s",
			ErrNetworkMismatch, hash, b.network.Reference)
	}
	return nil
}

// Provision seeds the network's immutable canonical configuration and
// establishes the scanner's checkpoint. It must succeed before Tasks are
// scheduled; a runtime that has not provisioned contributes no tasks.
func (b *Bundle) Provision(ctx context.Context) error {
	if b == nil {
		return ErrDisabled
	}
	// Before anything durable is written. Provisioning creates an IMMUTABLE
	// CAIP-2 identity row, so a wrong node caught after this point leaves a
	// permanent mainnet identity over devnet data.
	if err := b.verifyGenesis(ctx); err != nil {
		return err
	}
	if err := provisioning.Seed(ctx, b.db, []provisioning.Network{{
		BlockchainID: b.network.BlockchainID,
		Namespace:    Namespace, Reference: b.network.Reference,
		NativeDecimals: NativeDecimals, RequiredConfirmations: b.requiredConf,
		ProvisioningReason: provisioningReason, VerificationSource: verificationSource,
		Signer: b.network.Signer, SweepEnabled: b.network.SweepEnabled,
	}}, b.config.Owner); err != nil {
		return fmt.Errorf("provision canonical Solana configuration: %w", err)
	}

	// The decoder is pinned to the activated allowlist revision, so an admitted
	// SPL asset is parsed from the moment it is activated and the scanner's
	// cursor is bound to exactly one parsing contract.
	snapshot, err := runtimeassets.Load(ctx, b.db, b.network.BlockchainID)
	if err != nil {
		return fmt.Errorf("load canonical Solana assets: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return fmt.Errorf("compose canonical Solana decoder: %w", err)
	}
	scanner, err := live.NewScanner(b.db, b.source, decoder, b.writer, live.Config{
		BlockchainID: b.network.BlockchainID, AllowlistRevision: snapshot.Revision,
		Owner: b.config.Owner, Provider: "solana-rpc",
		LeaseDuration: b.config.ScannerLeaseDuration,
		MaxReorgDepth: b.config.MaxReorgDepth,
		// The confirmation worker owns reorg posting reversal for Solana exactly
		// as it does for EVM.
		ReorgProjector: b.processor,
	})
	if err != nil {
		return fmt.Errorf("compose canonical Solana scanner: %w", err)
	}
	watchdog, err := checkpointhealth.NewWatchdog(
		b.db, b.network.BlockchainID, live.Stream, b.config.ScannerStaleAfter)
	if err != nil {
		return fmt.Errorf("compose canonical Solana checkpoint watchdog: %w", err)
	}
	if _, err := live.ProvisionAll(ctx, scanner); err != nil {
		return fmt.Errorf("provision canonical Solana checkpoint: %w", err)
	}
	b.scanner, b.watchdog = scanner, watchdog
	b.provisioned = true
	return nil
}

// Ready reports whether the runtime has provisioned and may contribute tasks.
func (b *Bundle) Ready() bool { return b != nil && b.provisioned }

// NetworkID is the blockchain this runtime serves.
func (b *Bundle) NetworkID() uuid.UUID {
	if b == nil {
		return uuid.Nil
	}
	return b.network.BlockchainID
}

// Tasks returns the three durable loops: ingest, confirm, and watch for a
// stalled cursor. An unprovisioned bundle contributes none, so a partially
// composed runtime can never half-run.
func (b *Bundle) Tasks() []tasks.Task {
	if !b.Ready() {
		return nil
	}
	liveCycle := b.config.ScannerPollInterval
	confirmationCycle := b.config.ConfirmationPollInterval
	watchdogCycle := b.config.WatchdogPollInterval
	networkID := b.network.BlockchainID
	return []tasks.Task{
		{
			Name:    "canonical-solana-live-" + networkID.String(),
			Timeout: b.config.ScannerDrainTimeout, CycleDelay: &liveCycle,
			Do: func(ctx context.Context) error {
				_, err := live.Drain(ctx, b.scanner, b.config.LiveDrainMaxSteps)
				return err
			},
		},
		{
			Name:    "canonical-solana-confirmation-" + networkID.String(),
			Timeout: b.config.ConfirmationTimeout, CycleDelay: &confirmationCycle,
			Do: func(ctx context.Context) error {
				_, err := confirmationworker.Drain(
					ctx, b.processor, networkID, live.Stream,
					b.config.ConfirmationDrainMaxTransactions,
				)
				return err
			},
		},
		{
			Name:    "canonical-solana-watchdog-" + networkID.String(),
			Timeout: b.config.WatchdogTimeout, CycleDelay: &watchdogCycle,
			Do: func(ctx context.Context) error {
				_, err := b.watchdog.RunOnce(ctx)
				return err
			},
		},
	}
}

// validate enforces the relationships between knobs. The important ones are the
// two that can lose money or stall the cursor silently: a drain that outlives
// its own lease would let a second replica commit the same slot, and a stale
// threshold below the poll interval would make the watchdog alarm constantly.
func validate(config *Config) error {
	if config.Owner == "" {
		return errors.New("canonical Solana runtime requires a lease owner")
	}
	if len(config.Owner) > 255 {
		return errors.New("canonical Solana lease owner exceeds 255 characters")
	}
	if config.RequiredConfirmations <= 0 || config.RequiredConfirmations > 10_000 {
		return errors.New("canonical Solana confirmations must be between 1 and 10000")
	}
	if config.MaxReorgDepth == 0 || config.MaxReorgDepth > 100_000 {
		return errors.New("canonical Solana maximum reorg depth must be between 1 and 100000")
	}
	for name, value := range map[string]time.Duration{
		"SOLANA_SCANNER_POLL_INTERVAL":      config.ScannerPollInterval,
		"SOLANA_SCANNER_DRAIN_TIMEOUT":      config.ScannerDrainTimeout,
		"SOLANA_SCANNER_LEASE_DURATION":     config.ScannerLeaseDuration,
		"SOLANA_SCANNER_STALE_AFTER":        config.ScannerStaleAfter,
		"SOLANA_CONFIRMATION_POLL_INTERVAL": config.ConfirmationPollInterval,
		"SOLANA_CONFIRMATION_TIMEOUT":       config.ConfirmationTimeout,
		"SOLANA_WATCHDOG_POLL_INTERVAL":     config.WatchdogPollInterval,
		"SOLANA_WATCHDOG_TIMEOUT":           config.WatchdogTimeout,
	} {
		if value <= 0 {
			return fmt.Errorf("%s must be positive", name)
		}
	}
	if config.ScannerDrainTimeout >= config.ScannerLeaseDuration {
		return errors.New(
			"SOLANA_SCANNER_DRAIN_TIMEOUT must be shorter than SOLANA_SCANNER_LEASE_DURATION")
	}
	if config.ScannerStaleAfter <= config.ScannerPollInterval {
		return errors.New(
			"SOLANA_SCANNER_STALE_AFTER must exceed SOLANA_SCANNER_POLL_INTERVAL")
	}
	if config.LiveDrainMaxSteps <= 0 || config.LiveDrainMaxSteps > 10_000 {
		return errors.New("SOLANA_LIVE_DRAIN_MAX_STEPS must be between 1 and 10000")
	}
	if config.ConfirmationDrainMaxTransactions <= 0 ||
		config.ConfirmationDrainMaxTransactions > 10_000 {
		return errors.New(
			"SOLANA_CONFIRMATION_DRAIN_MAX_TRANSACTIONS must be between 1 and 10000")
	}
	return nil
}
