// Package runtime composes XRPL's canonical ingestion: the live scanner, the
// confirmation worker and the checkpoint watchdog, over the chain-neutral
// machinery in chainsync/scan.
//
// It is deliberately small. Everything durable — the lease, the cursor, reorg
// rewind, the checkpoint advance, confirmation progress, the health watchdog —
// is shared with EVM and Tron. What lives here is only XRPL's composition:
// which node to read, which stream to own, and how often to poll.
//
// Disabled by default. A deployment opts in explicitly, and the bundle refuses
// to start rather than run partially configured.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/checkpointhealth"
	"fiatless/internal/chainsync/provisioning"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	"fiatless/internal/chainsync/xrpl/live"
	"fiatless/internal/chainsync/xrpl/runtimeassets"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The XRP Ledger's CAIP-2 references, which are ordinals rather than chain IDs
// or genesis hashes.
const (
	MainnetReference = "0"
	TestnetReference = "1"
	DevnetReference  = "2"

	// Namespace is XRPL's CAIP-2 namespace.
	Namespace = "xrpl"

	// NativeDecimals is XRP's scale. It is defined once next to the decoder's
	// own fixed drops scale so the two cannot drift apart.
	NativeDecimals = runtimeassets.NativeDecimals

	provisioningReason = "canonical XRPL provisioning"
	// verificationSource is recorded verbatim in the native asset's lifecycle
	// row, which provisioning activates with deposits and withdrawals enabled.
	// It must not name a network: this runtime accepts the mainnet reference
	// too, and a row claiming "xrpl-testnet" on mainnet is an audit trail that
	// lies about which chain the money is on. (Tron's copy of this constant has
	// that defect; Bitcoin's does not.)
	verificationSource = "provisioning:xrpl"

	// provider names the node flavour on every canonical observation key.
	provider = "xrpl-jsonrpc"
)

// RequiredConfirmations and MaxReorgDepth are constants rather than knobs
// because on XRPL neither one is a tuning decision — both follow from the
// protocol, and every value an operator could pick instead is wrong.
//
// A ledger is either validated by consensus or it is not, and a validated
// ledger is final immediately: there is no probabilistic settlement to wait
// out. The Source only ever serves validated ledgers and reports one as all
// three heads, so a transaction is final the moment its own ledger is
// committed. One confirmation is exactly that ("processed - inclusion + 1"),
// and a larger number would just delay every deposit by a multiple of four
// seconds while adding no safety.
//
// MaxReorgDepth is therefore not a reorg window but a tripwire. A validated
// ledger cannot be replaced, so the scanner reaching its reorg path at all
// means the assumption this whole runtime rests on is false — a node served a
// forked history, or was swapped for one on a different network. 1 is the
// floor scan.Config accepts (0 is refused outright), which keeps the quiet
// self-repair path as short as it can be: anything divergent beyond a single
// ledger exhausts the search, halts the lane with reorg_depth_exceeded, and —
// through migration 31 — stops admitting withdrawals until a human looks. A
// generous depth here would instead let the scanner quietly rewrite dozens of
// "final" ledgers and never say so.
//
// The residual is one ledger: a single-ledger divergence would still be
// repaired by a rewind rather than reported. That cannot be closed from here
// without changing the shared scanner, and the rewind is at least atomic and
// posting-reversing rather than a silent overwrite.
//
// This constant is NOT XRPL's bootstrap setback, which is what MaxReorgDepth
// additionally means on a chain whose node exposes no safe/finalized tag. The
// XRPL Source always reports both, so provisioning anchors exactly at the
// validated head and never subtracts this value.
const (
	RequiredConfirmations = int64(1)
	MaxReorgDepth         = uint64(1)
)

// Config is every bounded knob this runtime exposes. Zero values take the
// defaults below, and every relationship between them is validated once at
// construction so a misconfigured deployment fails at startup rather than
// mid-ledger.
type Config struct {
	// Enabled gates the whole runtime. Default ON: it is the only ingestion
	// path this chain has, so a deployment that turns it off records nothing
	// while appearing healthy — which is why the composition root refuses it
	// (see requireCanonical) rather than starting idle.
	Enabled bool `env:"XRPL_CANONICAL_ENABLED, default=true"`
	// Owner identifies this replica in the durable scanner lease.
	Owner string `env:"XRPL_CANONICAL_OWNER"`

	// ScannerPollInterval tracks the ~4 second ledger close interval. Polling
	// faster only burns the node's rate limit on ledgers that have not closed.
	ScannerPollInterval  time.Duration `env:"XRPL_SCANNER_POLL_INTERVAL, default=4s"`
	ScannerDrainTimeout  time.Duration `env:"XRPL_SCANNER_DRAIN_TIMEOUT, default=60s"`
	ScannerLeaseDuration time.Duration `env:"XRPL_SCANNER_LEASE_DURATION, default=90s"`
	// ScannerStaleAfter is roughly thirty missed ledgers, which is far past any
	// ordinary close-time jitter and squarely in "this node stopped answering".
	ScannerStaleAfter time.Duration `env:"XRPL_SCANNER_STALE_AFTER, default=2m"`
	LiveDrainMaxSteps int           `env:"XRPL_LIVE_DRAIN_MAX_STEPS, default=25"`

	ConfirmationPollInterval         time.Duration `env:"XRPL_CONFIRMATION_POLL_INTERVAL, default=5s"`
	ConfirmationTimeout              time.Duration `env:"XRPL_CONFIRMATION_TIMEOUT, default=60s"`
	ConfirmationDrainMaxTransactions int           `env:"XRPL_CONFIRMATION_DRAIN_MAX_TRANSACTIONS, default=200"`

	WatchdogPollInterval time.Duration `env:"XRPL_WATCHDOG_POLL_INTERVAL, default=30s"`
	WatchdogTimeout      time.Duration `env:"XRPL_WATCHDOG_TIMEOUT, default=30s"`
}

// Network is the single XRPL network this runtime serves. Issued currencies are
// not provisioned here — they are ADMITTED, one at a time, against an issuer the
// operator approved first — and this runtime picks them up from the activated
// allowlist revision like any other asset. An allowlisted asset the decoder
// still cannot key fails startup loudly rather than ingesting ledgers with one
// asset's movements missing. See chainsync/xrpl/runtimeassets.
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
	// source is held as the concrete type, not live.Source: the scanner only
	// ever reads forward from a cursor, and verifyNetwork needs to ask the node
	// what it is. It satisfies live.Source, so the scanner is unaffected.
	source      *chainxrpl.Source
	writer      live.Writer
	scanner     *live.Scanner
	watchdog    *checkpointhealth.Watchdog
	processor   *confirmationworker.Processor
	config      Config
	provisioned bool
}

var ErrDisabled = errors.New("canonical XRPL runtime is disabled")

// New composes the runtime. It returns (nil, nil) when the runtime is disabled,
// which is the ordinary case for a deployment that does not run XRPL.
//
// node carries the rippled JSON-RPC endpoint and the deployment's rate-limited
// HTTP client. The XRPL Source speaks JSON-RPC itself, so unlike EVM and Tron
// there is no node adapter interface in between.
func New(
	db *gorm.DB, node chainxrpl.SourceConfig, network Network, config Config,
) (*Bundle, error) {
	if !config.Enabled {
		return nil, nil
	}
	if db == nil {
		return nil, errors.New("canonical XRPL runtime requires a database")
	}
	if network.BlockchainID == uuid.Nil {
		return nil, errors.New("canonical XRPL runtime requires a blockchain ID")
	}
	switch network.Reference {
	case MainnetReference, TestnetReference, DevnetReference:
	default:
		return nil, fmt.Errorf(
			"canonical XRPL runtime does not recognise network reference %q", network.Reference)
	}
	if err := validate(&config); err != nil {
		return nil, err
	}

	source, err := chainxrpl.NewSource(node)
	if err != nil {
		return nil, fmt.Errorf("compose XRPL source: %w", err)
	}
	// XRPL classic addresses are case-sensitive base58check on the ripple
	// alphabet, so the canonical writer must compare them exactly. Folding case
	// here would let two distinct addresses collide onto one balance — and
	// lowering one yields a string no valid address equals, so the wallet
	// predicate would instead match nothing at all.
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(network.BlockchainID, canonical.AddressExact))
	if err != nil {
		return nil, fmt.Errorf("compose XRPL canonical writer: %w", err)
	}
	processor, err := confirmationworker.NewProcessor(db, config.Owner)
	if err != nil {
		return nil, fmt.Errorf("compose XRPL confirmation processor: %w", err)
	}

	// The scanner is deliberately not built here. Its decoder comes from the
	// activated allowlist revision, and on a fresh deployment that revision does
	// not exist until Provision seeds it.
	return &Bundle{
		db: db, network: network, source: source, writer: writer,
		processor: processor, config: config,
	}, nil
}

// ErrNetworkMismatch means the node is not serving this runtime's network.
var ErrNetworkMismatch = errors.New("XRPL node serves a different network")

// verifyNetwork refuses a node that is not serving this runtime's network.
//
// Genesis cannot answer this on XRPL: mainnet's ledger history below index
// 32570 was lost early in the network's life, so there is no genesis ledger to
// compare. server_info's network_id is the only signal, and it reports exactly
// the ordinals this package uses as CAIP-2 references.
//
// Nothing else on the path checks. A mainnet-configured deployment pointed at
// Testnet — a copy-pasted node URL, or a provider endpoint that changed — would
// provision a mainnet CAIP-2 identity, ingest testnet ledgers into it, and
// credit worthless testnet XRP as real deposits. No error anywhere, and the
// identity row is immutable once written.
//
// A node that cannot name its network is refused rather than assumed: see
// chainxrpl.ErrNetworkIDUnavailable for why silence would otherwise read as
// Mainnet.
func (b *Bundle) verifyNetwork(ctx context.Context) error {
	id, err := b.source.NetworkID(ctx)
	if err != nil {
		return fmt.Errorf("verify XRPL node network: %w", err)
	}
	if reference := strconv.FormatUint(uint64(id), 10); reference != b.network.Reference {
		return fmt.Errorf("%w: node reports network %s, this runtime serves %s",
			ErrNetworkMismatch, reference, b.network.Reference)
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
	// permanent mainnet identity over testnet data.
	if err := b.verifyNetwork(ctx); err != nil {
		return err
	}
	if err := provisioning.Seed(ctx, b.db, []provisioning.Network{{
		BlockchainID: b.network.BlockchainID,
		Namespace:    Namespace, Reference: b.network.Reference,
		NativeDecimals: NativeDecimals, RequiredConfirmations: RequiredConfirmations,
		ProvisioningReason: provisioningReason, VerificationSource: verificationSource,
		Signer: b.network.Signer, SweepEnabled: b.network.SweepEnabled,
	}}, b.config.Owner); err != nil {
		return fmt.Errorf("provision canonical XRPL configuration: %w", err)
	}

	// The decoder is pinned to the activated allowlist revision, so the scanner's
	// cursor is bound to exactly one parsing contract. It is built from the SAME
	// loader and the same Decoder() the bounded-history adapter uses, so live
	// ingestion and backfill parse identically by construction rather than by two
	// implementations agreeing. An allowlisted asset neither can key fails here
	// rather than being ignored at ingest time.
	snapshot, err := runtimeassets.Load(ctx, b.db, b.network.BlockchainID)
	if err != nil {
		return fmt.Errorf("load canonical XRPL assets: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return fmt.Errorf("compose canonical XRPL decoder: %w", err)
	}
	scanner, err := live.NewScanner(b.db, b.source, decoder, b.writer, live.Config{
		BlockchainID: b.network.BlockchainID, AllowlistRevision: snapshot.Revision,
		Owner: b.config.Owner, Provider: provider,
		LeaseDuration: b.config.ScannerLeaseDuration,
		MaxReorgDepth: MaxReorgDepth,
		// The confirmation worker owns reorg posting reversal for XRPL exactly as
		// it does for EVM. It should never fire here; wiring it anyway is what
		// makes the tripwire safe to trip.
		ReorgProjector: b.processor,
	})
	if err != nil {
		return fmt.Errorf("compose canonical XRPL scanner: %w", err)
	}
	watchdog, err := checkpointhealth.NewWatchdog(
		b.db, b.network.BlockchainID, live.Stream, b.config.ScannerStaleAfter)
	if err != nil {
		return fmt.Errorf("compose canonical XRPL checkpoint watchdog: %w", err)
	}
	if _, err := live.ProvisionAll(ctx, scanner); err != nil {
		return fmt.Errorf("provision canonical XRPL checkpoint: %w", err)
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
			Name:    "canonical-xrpl-live-" + networkID.String(),
			Timeout: b.config.ScannerDrainTimeout, CycleDelay: &liveCycle,
			Do: func(ctx context.Context) error {
				_, err := live.Drain(ctx, b.scanner, b.config.LiveDrainMaxSteps)
				return err
			},
		},
		{
			Name:    "canonical-xrpl-confirmation-" + networkID.String(),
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
			Name:    "canonical-xrpl-watchdog-" + networkID.String(),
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
// its own lease would let a second replica commit the same ledger, and a stale
// threshold below the poll interval would make the watchdog alarm constantly.
func validate(config *Config) error {
	if config.Owner == "" {
		return errors.New("canonical XRPL runtime requires a lease owner")
	}
	if len(config.Owner) > 255 {
		return errors.New("canonical XRPL lease owner exceeds 255 characters")
	}
	for name, value := range map[string]time.Duration{
		"XRPL_SCANNER_POLL_INTERVAL":      config.ScannerPollInterval,
		"XRPL_SCANNER_DRAIN_TIMEOUT":      config.ScannerDrainTimeout,
		"XRPL_SCANNER_LEASE_DURATION":     config.ScannerLeaseDuration,
		"XRPL_SCANNER_STALE_AFTER":        config.ScannerStaleAfter,
		"XRPL_CONFIRMATION_POLL_INTERVAL": config.ConfirmationPollInterval,
		"XRPL_CONFIRMATION_TIMEOUT":       config.ConfirmationTimeout,
		"XRPL_WATCHDOG_POLL_INTERVAL":     config.WatchdogPollInterval,
		"XRPL_WATCHDOG_TIMEOUT":           config.WatchdogTimeout,
	} {
		if value <= 0 {
			return fmt.Errorf("%s must be positive", name)
		}
	}
	if config.ScannerDrainTimeout >= config.ScannerLeaseDuration {
		return errors.New(
			"XRPL_SCANNER_DRAIN_TIMEOUT must be shorter than XRPL_SCANNER_LEASE_DURATION")
	}
	if config.ScannerStaleAfter <= config.ScannerPollInterval {
		return errors.New(
			"XRPL_SCANNER_STALE_AFTER must exceed XRPL_SCANNER_POLL_INTERVAL")
	}
	if config.LiveDrainMaxSteps <= 0 || config.LiveDrainMaxSteps > 10_000 {
		return errors.New("XRPL_LIVE_DRAIN_MAX_STEPS must be between 1 and 10000")
	}
	if config.ConfirmationDrainMaxTransactions <= 0 ||
		config.ConfirmationDrainMaxTransactions > 10_000 {
		return errors.New(
			"XRPL_CONFIRMATION_DRAIN_MAX_TRANSACTIONS must be between 1 and 10000")
	}
	return nil
}
