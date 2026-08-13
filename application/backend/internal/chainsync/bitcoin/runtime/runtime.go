// Package runtime composes Bitcoin's canonical ingestion: the live scanner, the
// confirmation worker and the checkpoint watchdog, over the chain-neutral
// machinery in chainsync/scan.
//
// It is deliberately small. Everything durable — the lease, the cursor, reorg
// rewind, the checkpoint advance, confirmation progress, the health watchdog —
// is shared with EVM and Tron. What lives here is only Bitcoin's composition:
// which node to read, which stream to own, how often to poll, and the one
// startup question no other chain has to ask (can this node serve prevouts?).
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

	"fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/chainsync/bitcoin/live"
	"fiatless/internal/chainsync/bitcoin/runtimeassets"
	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/checkpointhealth"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/tasks"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Bitcoin's CAIP-2 references are the first 32 hex characters of each network's
// genesis block hash, per CAIP-2's bip122 namespace. They are truncated because
// a full 64-character hash exceeds the 32-character reference limit that both
// the spec and the database CHECK enforce.
const (
	MainnetReference  = "000000000019d6689c085ae165831e93"
	Testnet3Reference = "000000000933ea01ad0ee984209779ba"
	Testnet4Reference = "00000000da84f2bafbbc53dee25a72ae"
	SignetReference   = "00000008819873e925422c1ff0f99f7c"
	RegtestReference  = "0f9188f13cb7b2c71f2a335e3a4fc328"

	// Namespace is Bitcoin's CAIP-2 namespace, shared by every chain that
	// identifies itself by genesis hash.
	Namespace = "bip122"

	// NativeDecimals is BTC's scale: 1 BTC is 10^8 satoshis.
	NativeDecimals = 8

	// Provider records which kind of node produced a checkpoint. Only Bitcoin
	// Core can: verbosity 3 is what resolves an input's prevout, and no explorer
	// exposes it.
	Provider = "bitcoin-core"

	provisioningReason = "canonical Bitcoin provisioning"
	verificationSource = "provisioning:bitcoin"
)

// NodeRPC is everything this runtime needs from a Bitcoin node: the scanner's
// three read methods plus the startup-only capability report. They are required
// together because a node that cannot answer getblockchaininfo cannot be proven
// able to serve prevouts either, and an unproven node mis-ingests silently.
type NodeRPC interface {
	bitcoin.RPC
	bitcoin.ChainInfoRPC
}

// Config is every bounded knob this runtime exposes. Zero values take the
// defaults below, and every relationship between them is validated once at
// construction so a misconfigured deployment fails at startup rather than
// mid-block.
type Config struct {
	// Enabled gates the whole runtime. Default ON: it is the only ingestion
	// path this chain has, so a deployment that turns it off records nothing
	// while appearing healthy — which is why the composition root refuses it
	// (see requireCanonical) rather than starting idle.
	Enabled bool `env:"BITCOIN_CANONICAL_ENABLED, default=true"`
	// Owner identifies this replica in the durable scanner lease.
	Owner string `env:"BITCOIN_CANONICAL_OWNER"`
	// RequiredConfirmations is the count-based policy seeded at provisioning.
	// Six is Bitcoin's conventional finality and the near-universal exchange
	// deposit rule: at a ten-minute target it is about an hour of work, and the
	// probability of an attacker with a minority of hashrate reversing it is
	// already negligible. It is not a safety margin over a faster consensus the
	// way Tron's 25 is — Bitcoin has no notion of solidity at all, so depth is
	// the only finality there is.
	RequiredConfirmations int64 `env:"BITCOIN_CANONICAL_CONFIRMATIONS, default=6"`
	// MaxReorgDepth bounds how far the scanner will rewind before halting for an
	// operator. It is a tripwire, not a window: a rewind within it is repaired
	// quietly, and one beyond it stops the lane with reorg_depth_exceeded.
	//
	// It must therefore stay BELOW RequiredConfirmations, which validate()
	// enforces. Reverting d blocks reverses one that had d confirmations, so any
	// depth at or above the policy rewrites a transaction this deployment has
	// already called confirmed — and on Bitcoin that is not only a posting to
	// reverse: bitcoinutxo materialises coins on confirmation and hands them to
	// the reservation lane, where they may already be reserved, signed, or spent
	// by a transaction that is out on the network. None of that is undoable, so
	// the only correct response is to stop and fetch a human.
	//
	// Five under the default six confirmations is the deepest quiet self-repair
	// that never touches a confirmed coin. The deepest post-2013 mainnet reorg
	// was four blocks, so it still absorbs every rewind anyone has observed.
	MaxReorgDepth uint64 `env:"BITCOIN_CANONICAL_MAX_REORG_DEPTH, default=5"`

	// A ten-minute block target makes a three-second poll two hundred wasted
	// round trips per block. Thirty seconds costs at most 30s of extra deposit
	// latency on a 600s cadence, which is 5% of one confirmation out of six.
	ScannerPollInterval  time.Duration `env:"BITCOIN_SCANNER_POLL_INTERVAL, default=30s"`
	ScannerDrainTimeout  time.Duration `env:"BITCOIN_SCANNER_DRAIN_TIMEOUT, default=120s"`
	ScannerLeaseDuration time.Duration `env:"BITCOIN_SCANNER_LEASE_DURATION, default=300s"`
	ScannerStaleAfter    time.Duration `env:"BITCOIN_SCANNER_STALE_AFTER, default=10m"`
	// A verbosity-3 mainnet block is tens of megabytes, so a drain step is far
	// more expensive here than on an account-model chain. Ten steps is a catch-up
	// budget, not a steady-state one: at the block target the scanner has nothing
	// to do on all but one poll in twenty.
	LiveDrainMaxSteps int `env:"BITCOIN_LIVE_DRAIN_MAX_STEPS, default=10"`

	// Confirmations can only advance when a block does, so polling faster than
	// the block target buys nothing.
	ConfirmationPollInterval         time.Duration `env:"BITCOIN_CONFIRMATION_POLL_INTERVAL, default=60s"`
	ConfirmationTimeout              time.Duration `env:"BITCOIN_CONFIRMATION_TIMEOUT, default=120s"`
	ConfirmationDrainMaxTransactions int           `env:"BITCOIN_CONFIRMATION_DRAIN_MAX_TRANSACTIONS, default=200"`

	WatchdogPollInterval time.Duration `env:"BITCOIN_WATCHDOG_POLL_INTERVAL, default=60s"`
	WatchdogTimeout      time.Duration `env:"BITCOIN_WATCHDOG_TIMEOUT, default=30s"`
}

// Network is the single Bitcoin network this runtime serves. It carries no
// asset configuration: Bitcoin has exactly one asset and the seeder provisions
// it, because there is no token standard to admit a second one through.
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
	db           *gorm.DB
	network      Network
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
	ErrDisabled = errors.New("canonical Bitcoin runtime is disabled")
	// ErrNetworkMismatch means the node is serving a different Bitcoin network
	// than this runtime is configured for. Nothing downstream can detect that on
	// its own: signet blocks ingested under a mainnet identity produce deposits
	// that look exactly like real ones.
	ErrNetworkMismatch = errors.New("Bitcoin node serves a different network")
)

// New composes the runtime. It returns (nil, nil) when the runtime is disabled,
// which is the ordinary case for a deployment that does not run Bitcoin.
func New(db *gorm.DB, rpc NodeRPC, network Network, config Config) (*Bundle, error) {
	if !config.Enabled {
		return nil, nil
	}
	if db == nil || rpc == nil {
		return nil, errors.New("canonical Bitcoin runtime requires a database and a node RPC")
	}
	if network.BlockchainID == uuid.Nil {
		return nil, errors.New("canonical Bitcoin runtime requires a blockchain ID")
	}
	switch network.Reference {
	case MainnetReference, Testnet3Reference, Testnet4Reference,
		SignetReference, RegtestReference:
	default:
		return nil, fmt.Errorf(
			"canonical Bitcoin runtime does not recognise network reference %q", network.Reference)
	}
	if err := validate(&config); err != nil {
		return nil, err
	}

	source, err := bitcoin.NewRPCSource(rpc, bitcoin.RPCSourceConfig{})
	if err != nil {
		return nil, fmt.Errorf("compose Bitcoin source: %w", err)
	}
	// Bitcoin addresses are case-significant in both encodings it uses:
	// base58check is mixed-case by construction and bech32 checksums over the
	// lowercase form. Folding either would produce a string no real address
	// equals, and two distinct addresses could collide onto one balance.
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(network.BlockchainID, canonical.AddressExact))
	if err != nil {
		return nil, fmt.Errorf("compose Bitcoin canonical writer: %w", err)
	}
	processor, err := confirmationworker.NewProcessor(db, config.Owner)
	if err != nil {
		return nil, fmt.Errorf("compose Bitcoin confirmation processor: %w", err)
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

// Provision seeds the network's immutable canonical configuration and
// establishes the scanner's checkpoint. It must succeed before Tasks are
// scheduled; a runtime that has not provisioned contributes no tasks.
func (b *Bundle) Provision(ctx context.Context) error {
	if b == nil {
		return ErrDisabled
	}
	if err := provisioning.Seed(ctx, b.db, []provisioning.Network{{
		BlockchainID: b.network.BlockchainID,
		Namespace:    Namespace, Reference: b.network.Reference,
		NativeDecimals: NativeDecimals, RequiredConfirmations: b.requiredConf,
		ProvisioningReason: provisioningReason, VerificationSource: verificationSource,
		Signer: b.network.Signer, SweepEnabled: b.network.SweepEnabled,
	}}, b.config.Owner); err != nil {
		return fmt.Errorf("provision canonical Bitcoin configuration: %w", err)
	}

	snapshot, err := runtimeassets.Load(ctx, b.db, b.network.BlockchainID)
	if err != nil {
		return fmt.Errorf("load canonical Bitcoin assets: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return fmt.Errorf("compose canonical Bitcoin decoder: %w", err)
	}
	scanner, err := live.NewScanner(b.db, b.source, decoder, b.writer, live.Config{
		BlockchainID: b.network.BlockchainID, AllowlistRevision: snapshot.Revision,
		Owner: b.config.Owner, Provider: Provider,
		LeaseDuration: b.config.ScannerLeaseDuration,
		MaxReorgDepth: b.config.MaxReorgDepth,
		// The confirmation worker owns reorg posting reversal for Bitcoin exactly
		// as it does for EVM.
		ReorgProjector: b.processor,
	})
	if err != nil {
		return fmt.Errorf("compose canonical Bitcoin scanner: %w", err)
	}
	watchdog, err := checkpointhealth.NewWatchdog(
		b.db, b.network.BlockchainID, live.Stream, b.config.ScannerStaleAfter)
	if err != nil {
		return fmt.Errorf("compose canonical Bitcoin checkpoint watchdog: %w", err)
	}
	// The prevout preflight runs as the provisioning admission gate rather than
	// as a separate call, because that is the one moment the exact resume
	// position is known and no checkpoint has been written yet: a node pruned
	// above the cursor fails before the transaction starts.
	if _, err := live.ProvisionAllWithPreflight(
		ctx, b.preflightNode, scanner); err != nil {
		return fmt.Errorf("provision canonical Bitcoin checkpoint: %w", err)
	}
	b.scanner, b.watchdog = scanner, watchdog
	b.provisioned = true
	return nil
}

// preflightNode proves the node is both the RIGHT network and able to serve
// `getblock … 3` over the range this checkpoint is about to scan. Without the
// second, a pre-25.0 or over-pruned node is discovered only after it has
// silently dropped every debit in a block, because Core omits prevout rather
// than reporting that it cannot produce one.
func (b *Bundle) preflightNode(
	ctx context.Context, boundaries []live.ProvisionBoundary,
) error {
	if err := b.verifyGenesis(ctx); err != nil {
		return err
	}
	for _, boundary := range boundaries {
		if boundary.Position < 0 {
			return fmt.Errorf("canonical Bitcoin boundary position %d is negative", boundary.Position)
		}
		if err := bitcoin.PreflightPrevouts(ctx, b.rpc, uint64(boundary.Position)); err != nil {
			return err
		}
	}
	return nil
}

// verifyGenesis refuses a node that is not serving this runtime's network.
//
// The CAIP-2 reference IS the truncated genesis hash, so the node proves its own
// identity in one call with no lookup table to drift. Nothing else on the path
// checks: a mainnet-configured deployment pointed at a signet or regtest node
// would provision a mainnet identity, ingest that node's blocks into it, and
// credit worthless coins as BTC deposits without a single error.
func (b *Bundle) verifyGenesis(ctx context.Context) error {
	hash, err := b.rpc.BlockHash(ctx, 0)
	if err != nil {
		return fmt.Errorf("read Bitcoin genesis hash: %w", err)
	}
	hash = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(hash), "0x"))
	if len(hash) != 64 || !strings.HasPrefix(hash, b.network.Reference) {
		return fmt.Errorf("%w: node genesis %q is not %q", ErrNetworkMismatch, hash, b.network.Reference)
	}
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
			Name:    "canonical-bitcoin-live-" + networkID.String(),
			Timeout: b.config.ScannerDrainTimeout, CycleDelay: &liveCycle,
			Do: func(ctx context.Context) error {
				_, err := live.Drain(ctx, b.scanner, b.config.LiveDrainMaxSteps)
				return err
			},
		},
		{
			Name:    "canonical-bitcoin-confirmation-" + networkID.String(),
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
			Name:    "canonical-bitcoin-watchdog-" + networkID.String(),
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
// its own lease would let a second replica commit the same block, and a stale
// threshold below the poll interval would make the watchdog alarm constantly.
func validate(config *Config) error {
	if config.Owner == "" {
		return errors.New("canonical Bitcoin runtime requires a lease owner")
	}
	if len(config.Owner) > 255 {
		return errors.New("canonical Bitcoin lease owner exceeds 255 characters")
	}
	if config.RequiredConfirmations <= 0 || config.RequiredConfirmations > 10_000 {
		return errors.New("canonical Bitcoin confirmations must be between 1 and 10000")
	}
	if config.MaxReorgDepth == 0 || config.MaxReorgDepth > 100_000 {
		return errors.New("canonical Bitcoin maximum reorg depth must be between 1 and 100000")
	}
	// A rewind of d blocks reverses one that had d confirmations, so a depth at
	// or above the policy silently rewrites coins the UTXO lane already made
	// spendable — and a coin that is reserved, signed, or already spent on the
	// network cannot be un-created. Beyond this bound the scanner halts instead.
	if config.MaxReorgDepth >= uint64(config.RequiredConfirmations) {
		return fmt.Errorf(
			"BITCOIN_CANONICAL_MAX_REORG_DEPTH %d must be below BITCOIN_CANONICAL_CONFIRMATIONS %d",
			config.MaxReorgDepth, config.RequiredConfirmations)
	}
	for name, value := range map[string]time.Duration{
		"BITCOIN_SCANNER_POLL_INTERVAL":      config.ScannerPollInterval,
		"BITCOIN_SCANNER_DRAIN_TIMEOUT":      config.ScannerDrainTimeout,
		"BITCOIN_SCANNER_LEASE_DURATION":     config.ScannerLeaseDuration,
		"BITCOIN_SCANNER_STALE_AFTER":        config.ScannerStaleAfter,
		"BITCOIN_CONFIRMATION_POLL_INTERVAL": config.ConfirmationPollInterval,
		"BITCOIN_CONFIRMATION_TIMEOUT":       config.ConfirmationTimeout,
		"BITCOIN_WATCHDOG_POLL_INTERVAL":     config.WatchdogPollInterval,
		"BITCOIN_WATCHDOG_TIMEOUT":           config.WatchdogTimeout,
	} {
		if value <= 0 {
			return fmt.Errorf("%s must be positive", name)
		}
	}
	if config.ScannerDrainTimeout >= config.ScannerLeaseDuration {
		return errors.New(
			"BITCOIN_SCANNER_DRAIN_TIMEOUT must be shorter than BITCOIN_SCANNER_LEASE_DURATION")
	}
	if config.ScannerStaleAfter <= config.ScannerPollInterval {
		return errors.New(
			"BITCOIN_SCANNER_STALE_AFTER must exceed BITCOIN_SCANNER_POLL_INTERVAL")
	}
	if config.LiveDrainMaxSteps <= 0 || config.LiveDrainMaxSteps > 10_000 {
		return errors.New("BITCOIN_LIVE_DRAIN_MAX_STEPS must be between 1 and 10000")
	}
	if config.ConfirmationDrainMaxTransactions <= 0 ||
		config.ConfirmationDrainMaxTransactions > 10_000 {
		return errors.New(
			"BITCOIN_CONFIRMATION_DRAIN_MAX_TRANSACTIONS must be between 1 and 10000")
	}
	return nil
}
