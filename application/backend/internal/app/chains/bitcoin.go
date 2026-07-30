package chains

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/google/uuid"
	"github.com/gorilla/mux"

	"fiatless/internal/bitcoinoutbound"
	"fiatless/internal/bitcoinutxo"
	bitcoinsync "fiatless/internal/chainsync/bitcoin"
	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	bitcoinruntimeassets "fiatless/internal/chainsync/bitcoin/runtimeassets"
	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/historybackfill"
	historybitcoin "fiatless/internal/historybackfill/bitcoin"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	bitcoin_routes "fiatless/internal/routes/bitcoin"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"
	"fiatless/internal/wallets/bitcoin"
	btc_address "fiatless/pkg/blockchains/bitcoin/address"
	bitcoin_client "fiatless/pkg/blockchains/bitcoin/client"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type bitcoinConfig struct {
	// Mode is injected from config.Config before any network-derived value is
	// read. It deliberately has no env tag: MODE has one process-wide owner.
	Mode        config.Mode
	Mnemonic    string  `env:"BITCOIN_WALLET_MNEMONIC"`
	Passphrase  string  `env:"BITCOIN_WALLET_PASSPHRASE"`
	NodeUrl     string  `env:"BITCOIN_NODE_URL"`
	RPS         float64 `env:"BITCOIN_RPS, default=10"`
	AddressType string  `env:"BITCOIN_WALLET_ADDRESS_TYPE, default=p2tr"`

	// Bitcoin Core's JSON-RPC is authenticated; the canonical lane reads blocks
	// at verbosity 3, which no public endpoint offers, so these are required
	// whenever the canonical runtime is enabled.
	NodeUser     string `env:"BITCOIN_NODE_USER"`
	NodePassword string `env:"BITCOIN_NODE_PASSWORD"`

	// Canonical Bitcoin runtime (internal/chainsync/bitcoin/runtime). Default
	// OFF. When enabled the chain composes the canonical live/confirmation/
	// watchdog lane over the shared machinery in chainsync/scan, and the legacy
	// block parser must not also run: two writers on one network double-count.
	Canonical bitcoinruntime.Config

	// UTXOIngestPollInterval drives the lane that materialises the spendable
	// coin set from confirmed canonical transactions. It is not the scanner's
	// interval: this lane reads durable rows, never the node, so it is cheap and
	// its latency is bounded by confirmation depth rather than by polling.
	UTXOIngestPollInterval time.Duration `env:"BITCOIN_UTXO_INGEST_POLL_INTERVAL, default=30s"`
	UTXOIngestTimeout      time.Duration `env:"BITCOIN_UTXO_INGEST_TIMEOUT, default=60s"`

	// Outbound is the durable withdrawal execution lane
	// (internal/bitcoinoutbound). Default OFF, and only composed alongside the
	// canonical runtime and its UTXO ingester: the lane spends coins those two
	// materialise, and without them every withdrawal reports insufficient funds
	// — indistinguishable from an empty wallet.
	//
	// Refused outright on mainnet while G2's Bitcoin acceptance is open; see
	// refuseMainnetBitcoinOutbound.
	Outbound bitcoinoutbound.TaskConfig

	// HistoryIndexURL is the Esplora instance the wallet history backfill lane
	// discovers block heights from. Empty means Blockstream's public mainnet
	// endpoint, which is the wrong answer for any deployment that cares about
	// availability or privacy — point it at this deployment's own Esplora,
	// indexing the same node the canonical scanner reads.
	HistoryIndexURL string  `env:"BITCOIN_HISTORY_INDEX_URL"`
	HistoryIndexRPS float64 `env:"BITCOIN_HISTORY_INDEX_RPS, default=2"`

	// History bounds the wallet backfill lane. The values mirror the other four
	// chains', whose lane has the same shape.
	CheckpointMaximumAge   time.Duration `env:"BITCOIN_CHECKPOINT_MAXIMUM_AGE, default=10m"`
	HistoryMaximumAttempts int           `env:"BITCOIN_HISTORY_MAXIMUM_ATTEMPTS, default=10"`
	HistoryTaskTimeout     time.Duration `env:"BITCOIN_HISTORY_TASK_TIMEOUT"`
	// ExistingWalletEnrollmentLimit bounds how many pre-cutover deposit wallets
	// one history cycle enrolls, so a large existing address book converges
	// gradually instead of freezing the lane behind one huge pass.
	ExistingWalletEnrollmentLimit int `env:"BITCOIN_EXISTING_WALLET_ENROLLMENT_LIMIT, default=100"`
	History                       historybackfill.Config

	// Sweep consolidates deposit-address coins into the treasury. Default OFF,
	// and refused on mainnet by the same containment as Outbound.
	//
	// Off-mainnet the consequence of leaving it off is not cosmetic the way it is
	// on an account chain: Bitcoin withdrawals spend the treasury and nothing
	// else, so a deployment that never consolidates cannot pay out its deposits
	// at all.
	Sweep bitcoinoutbound.SweepSettings
}

type bitcoinChain struct {
	cfg     bitcoinConfig
	manager *bitcoin.WalletManager
	deps    Deps

	// bundle is the composed canonical runtime, non-nil only after a successful
	// Provision. ingester fills the UTXO set the withdrawal lane spends from.
	bundle   *bitcoinruntime.Bundle
	ingester *bitcoinutxo.Ingester
	// withdrawalWorker is the outbound lane, non-nil only when it is switched on.
	// It carries the consolidation lane too: the two share a signer, a node and a
	// fee source, and the sweep's signer is the same value with deposit keys.
	withdrawalWorker *bitcoinoutbound.Worker
	sweepWorker      *bitcoinoutbound.Worker
	sweepNetwork     bitcoinoutbound.SweepNetwork

	// The bounded history lane. All three are assigned together in Provision,
	// after the canonical runtime has provisioned: the boundary a history job
	// freezes IS that runtime's checkpoint, so there is nothing to enqueue
	// against before it exists.
	historyWorker      *historybackfill.Worker
	historyHook        *historybackfill.ActivationEnqueuer
	historyNetworkID   uuid.UUID
	historyTaskTimeout time.Duration

	// assetRevision is the immutable allowlist revision every decoder this
	// process composed for Bitcoin is pinned to. Published with the capability;
	// see pinAssetRevision.
	assetRevision int64
}

func (c *bitcoinChain) Name() string { return "Bitcoin" }

func (c *bitcoinChain) Config() any { return &c.cfg }

func (c *bitcoinChain) ApplyProcessMode(mode config.Mode) error {
	return applyProcessMode(&c.cfg.Mode, mode, c.Name())
}

func (c *bitcoinChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{constants.GetBitcoinBlockchainID(c.network())}
}

func (c *bitcoinChain) Init(d Deps) (bool, error) {
	if err := c.ApplyProcessMode(d.Mode); err != nil {
		return false, err
	}
	if c.cfg.Mnemonic == "" {
		return false, nil
	}
	c.deps = d

	addressType, err := parseBitcoinAddressType(c.cfg.AddressType)
	if err != nil {
		return false, err
	}

	_, keyGen := bitcoinKeyScheme(addressType, c.cfg.Mnemonic, c.cfg.Passphrase)

	rpcClient, err := bitcoin_client.NewBitcoinClient(c.cfg.NodeUrl, c.cfg.RPS)
	if err != nil {
		return false, fmt.Errorf("create bitcoin rpc client: %w", err)
	}
	client := bitcoin_client.NewBitcoin(rpcClient, c.network())

	c.manager = bitcoin.NewWalletManager(keyGen, client, d.Repos, c.network(), addressType)
	if err := c.manager.Init(); err != nil {
		return false, fmt.Errorf("initialize bitcoin wallet manager: %w", err)
	}
	return true, nil
}

func (c *bitcoinChain) RegisterRoutes(router *mux.Router) {
	bitcoin_routes.NewHandler(c.manager, c.deps.Repos, c.network()).Register(router)
}

func (c *bitcoinChain) DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error) {
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("resolve configured bitcoin address type: %w", err)
	}
	actualAddressType, err := externalBitcoinAddressType(mainWallet.GetAddressType())
	if err != nil {
		return nil, err
	}
	allocator, err := walletallocation.NewManagerAllocator(
		constants.GetBitcoinBlockchainID(c.network()),
		actualAddressType,
		func(ctx context.Context, id uuid.UUID) (string, error) {
			wallet, err := c.manager.CreateWalletWithID(ctx, id)
			if err != nil {
				return "", err
			}
			return wallet.GetAddress().String(), nil
		},
	)
	if err != nil {
		return nil, err
	}
	return []*walletallocation.ManagerAllocator{allocator}, nil
}

// externalBitcoinAddressType is the public API's spelling of a wallet type. It
// covers exactly the signable set — an unsignable type has no external spelling
// here, because advertising one would let a caller request deposit addresses
// this deployment could never spend.
func externalBitcoinAddressType(addressType btc_address.BitcoinAddressType) (string, error) {
	switch addressType {
	case btc_address.P2PKH:
		return "p2pkh", nil
	case btc_address.P2SH:
		return "p2sh", nil
	case btc_address.P2WPKH:
		return "bech32", nil
	case btc_address.P2TR:
		return "p2tr", nil
	default:
		return "", fmt.Errorf("unsupported configured bitcoin address type %d", addressType)
	}
}

func (c *bitcoinChain) network() models.BitcoinNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.BitcoinMainnet
	}
	return models.BitcoinSignet
}

// bitcoinWalletAddressTypes is the operator-facing spelling of every type this
// deployment can both allocate and spend.
const bitcoinWalletAddressTypes = "p2tr, p2wpkh, p2sh, p2pkh"

// parseBitcoinAddressType resolves BITCOIN_WALLET_ADDRESS_TYPE.
//
// Allocation takes its address type from the wallet this produces, so the one
// thing that must not happen here is returning a type the withdrawal signer
// cannot unlock: deposits would be credited and holds taken against coins no
// payout could ever move, and nothing would say so until the first withdrawal
// was attempted. address.Signable is that boundary, and it is the same
// statement the signer implements.
func parseBitcoinAddressType(s string) (btc_address.BitcoinAddressType, error) {
	normalized := strings.ToLower(strings.TrimSpace(s))
	var parsed btc_address.BitcoinAddressType
	switch normalized {
	case "p2tr":
		parsed = btc_address.P2TR
	case "p2wpkh":
		parsed = btc_address.P2WPKH
	case "p2pkh":
		parsed = btc_address.P2PKH
	case "p2sh":
		parsed = btc_address.P2SH
	default:
		return 0, fmt.Errorf("invalid bitcoin address type: %s. Available types: %s", s, bitcoinWalletAddressTypes)
	}
	if !parsed.Signable() {
		return 0, fmt.Errorf(
			"bitcoin address type %s cannot be spent by this deployment: the withdrawal "+
				"signer has no arm that unlocks it, so deposits to it would be credited "+
				"and never payable. Available types: %s",
			normalized, bitcoinWalletAddressTypes)
	}
	return parsed, nil
}

// bitcoinKeyScheme is the BIP a wallet type's addresses are derived under,
// together with the generator that produces them.
//
// The two are returned as one because the scheme name is what the custody
// binding records and the generator is what actually derived the treasury. They
// are not a label and an implementation: BIP-44, BIP-49, BIP-84 and BIP-86 each
// define the address type at their path, so a P2PKH address sitting at a BIP-84
// path is not what any standard wallet reconstructs from the mnemonic — the
// recovery procedure would look at the right seed and find nothing. That binding
// row is immutable, so the wrong scheme is a permanently wrong recovery
// procedure, not a correctable label.
func bitcoinKeyScheme(
	addressType btc_address.BitcoinAddressType, mnemonic, passphrase string,
) (string, wallet.KeyGenerator) {
	switch addressType {
	case btc_address.P2TR:
		return "bip86", wallet.NewBIP86KeyGenerator(mnemonic, passphrase)
	case btc_address.P2SH:
		return "bip49", wallet.NewBIP49KeyGenerator(mnemonic, passphrase)
	case btc_address.P2PKH:
		return "bip44", wallet.NewBIP44KeyGenerator(mnemonic, passphrase)
	default:
		return "bip84", wallet.NewBIP84KeyGenerator(mnemonic, passphrase)
	}
}

// refuseMainnetBitcoinOutbound contains the two Bitcoin money-state defects that
// have no recovery path yet (P0.6 and P0.7; docs/V1-DEFINITION-OF-DONE.md U3).
// Neither is a demonstrated double-pay — migration 42 refuses a second intent
// over different coins — but both strand real money with no safe forward move,
// so mainnet must not reach either lane until G2 lands the recovery.
//
// It runs BEFORE the runtime is composed rather than inside the lane builders
// the way Tron, Solana and XRPL do it: Bitcoin's provisioning writes the network
// identity, the custody binding and the native asset's sweep_enabled flag, so a
// refusal that fired after it would leave the database advertising a
// consolidation lane this process refused to run.
//
// Deposit ingestion is deliberately untouched. Leaving coins where they landed
// is the operator's cost decision, which is the rule the other chains' mainnet
// refusals already follow.
func refuseMainnetBitcoinOutbound(cfg bitcoinConfig) error {
	if cfg.Mode != config.ModeMainnet {
		return nil
	}
	if cfg.Outbound.Enabled {
		return errors.New(
			"BITCOIN_OUTBOUND_ENABLED=true is refused on mainnet: an ambiguous send that " +
				"later confirms strands the withdrawal — UTXO ingestion consumes its " +
				"reservation while settlement claims only broadcast/confirming, so the " +
				"recipient is paid, the holds stay taken, and no retry can rebuild the " +
				"consumed coins; mainnet Bitcoin runs deposit-only until G2 in " +
				"docs/V1-DEFINITION-OF-DONE.md lands")
	}
	if cfg.Sweep.Enabled {
		return errors.New(
			"BITCOIN_SWEEP_ENABLED=true is refused on mainnet: consolidation broadcasts " +
				"before it marks the run broadcast, and persists neither the exact wire " +
				"bytes nor a fenced attempt, so a crash or ambiguous send that confirms " +
				"leaves the run in signing with its coins consumed and no treasury " +
				"ownership link — deposit debits post with no compensating treasury " +
				"credit; mainnet Bitcoin runs deposit-only until G2 in " +
				"docs/V1-DEFINITION-OF-DONE.md lands")
	}
	return nil
}

// Provision composes and provisions the canonical Bitcoin runtime when
// BITCOIN_CANONICAL_ENABLED is set. It runs after Init and before any worker
// starts, satisfying chains.Provisioner, and is idempotent.
//
// Fail-closed: a configured-but-unprovisionable runtime aborts startup rather
// than falling back to the legacy parser, because the two disagree about what a
// deposit is and running both would double-count.
func (c *bitcoinChain) Provision(ctx context.Context) error {
	if !c.cfg.Canonical.Enabled {
		return requireCanonicalOnMainnet(
			"Bitcoin", c.cfg.Mode, c.cfg.Canonical.Enabled, "BITCOIN_CANONICAL_ENABLED")
	}
	if err := refuseMainnetBitcoinOutbound(c.cfg); err != nil {
		return err
	}
	node, err := bitcoinsync.NewNodeClient(bitcoinsync.NodeConfig{
		Endpoint: c.cfg.NodeUrl,
		Username: c.cfg.NodeUser,
		Password: c.cfg.NodePassword,
	})
	if err != nil {
		return fmt.Errorf("compose canonical Bitcoin node client: %w", err)
	}
	config := c.cfg.Canonical
	if config.Owner == "" {
		config.Owner = "fiatless-bitcoin"
	}
	signer, err := c.signerBinding()
	if err != nil {
		return err
	}
	// Read before the first loader composes. Everything below — the live
	// runtime, the UTXO ingester, both money lanes and the history decoder —
	// selects its assets between this read and the one at the end of Provision.
	revisionBefore, err := newestActivatedAllowlistRevision(
		ctx, c.deps.DB, constants.GetBitcoinBlockchainID(c.network()))
	if err != nil {
		return err
	}
	bundle, err := bitcoinruntime.New(c.deps.DB, node, bitcoinruntime.Network{
		BlockchainID: constants.GetBitcoinBlockchainID(c.network()),
		Reference:    c.canonicalReference(),
		Signer:       signer,
		// Bitcoin's consolidation lane does not consult sweep_enabled — it
		// selects from bitcoin_utxos, which canonical ingestion materialises —
		// but the flag is still set so the database describes what the
		// deployment actually does. A capability column that disagrees with
		// reality is how the next reader draws the wrong conclusion.
		SweepEnabled: c.cfg.Sweep.Enabled,
	}, config)
	if err != nil {
		return fmt.Errorf("compose canonical Bitcoin runtime: %w", err)
	}
	if bundle == nil {
		return nil
	}
	if err := bundle.Provision(ctx); err != nil {
		return fmt.Errorf("provision canonical Bitcoin runtime: %w", err)
	}

	// The UTXO ingester is composed only alongside the canonical runtime,
	// because it reads the rows that runtime writes. Without it the reservation
	// lane is a silent no-op: nothing mints a coin, so every withdrawal reports
	// insufficient funds and that is indistinguishable from an empty wallet.
	ingester, err := bitcoinutxo.NewIngester(
		c.deps.DB, bundle.NetworkID(), c.chainParams(), bitcoinutxo.IngestConfig{})
	if err != nil {
		return fmt.Errorf("compose Bitcoin UTXO ingester: %w", err)
	}
	c.bundle, c.ingester = bundle, ingester

	// The SAME node client the scanner reads through, not a second one: it is
	// authenticated, size-bounded and context-honouring, and a withdrawal
	// broadcast has no reason to bypass any of that.
	worker, err := c.buildWithdrawalWorker(bundle.NetworkID(), node)
	if err != nil {
		return fmt.Errorf("compose Bitcoin withdrawal worker: %w", err)
	}
	c.withdrawalWorker = worker

	sweep, network, err := c.buildSweepWorker(bundle.NetworkID(), node)
	if err != nil {
		return fmt.Errorf("compose Bitcoin consolidation worker: %w", err)
	}
	c.sweepWorker, c.sweepNetwork = sweep, network

	if err := c.composeHistory(ctx, bundle.NetworkID(), node); err != nil {
		return err
	}

	revisionAfter, err := newestActivatedAllowlistRevision(ctx, c.deps.DB, bundle.NetworkID())
	if err != nil {
		return err
	}
	pinned, err := pinAssetRevision("Bitcoin", revisionBefore, revisionAfter)
	if err != nil {
		return err
	}
	c.assetRevision = pinned
	return nil
}

// composeHistory builds the bounded wallet history lane.
//
// # Why it is not optional
//
// history_sync_status defaults to 'pending' and stays there until a job for the
// wallet completes. Every consolidation query requires 'completed', so a Bitcoin
// network with a canonical runtime and no history lane sweeps nothing — and
// since Bitcoin withdrawals spend the treasury and nothing else, a deployment
// that never consolidates cannot pay out any deposit at all. There is no
// operator switch here for that reason: the lane is composed with the runtime or
// the runtime should not be enabled.
//
// # The two trust domains, and which one is allowed to move money
//
// Esplora is asked WHICH BLOCKS touched an address, because Bitcoin Core has no
// address index and building one is a full re-index. The contents of those
// blocks are read through the same *bitcoinsync.RPCSource and decoded by the
// same allowlist-derived decoder the live scanner uses — the node client passed
// in here is the scanner's own. So the index can cost this lane wasted block
// reads, and it can be held to its own tip and row count, but it cannot describe
// a satoshi that reaches the ledger.
func (c *bitcoinChain) composeHistory(
	ctx context.Context, networkID uuid.UUID, node bitcoinsync.RPC,
) error {
	discovery, err := historybitcoin.NewEsploraDiscovery(c.cfg.HistoryIndexURL, c.cfg.HistoryIndexRPS)
	if err != nil {
		return fmt.Errorf("compose Bitcoin history discovery: %w", err)
	}
	source, err := bitcoinsync.NewRPCSource(node, bitcoinsync.RPCSourceConfig{})
	if err != nil {
		return fmt.Errorf("compose Bitcoin history block source: %w", err)
	}
	// The decoder comes from the ACTIVATED allowlist revision, exactly as the
	// scanner's does, and is loaded after Provision seeded it. A decoder built
	// from anything else would attribute the same block's effects differently in
	// history than in live.
	snapshot, err := bitcoinruntimeassets.Load(ctx, c.deps.DB, networkID)
	if err != nil {
		return fmt.Errorf("load canonical Bitcoin history assets: %w", err)
	}
	decoder, err := snapshot.Decoder()
	if err != nil {
		return fmt.Errorf("compose Bitcoin history decoder: %w", err)
	}
	adapter, err := historybitcoin.NewAdapter(networkID, discovery, source, decoder)
	if err != nil {
		return fmt.Errorf("compose Bitcoin history adapter: %w", err)
	}
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		return fmt.Errorf("compose Bitcoin history registry: %w", err)
	}
	// AddressExact must match the runtime writer's mode for this network.
	// base58check is mixed-case by construction and bech32 checksums over the
	// lowercase form, so folding either would let history and live credit
	// different wallets for the same output.
	writer, err := canonical.NewWriter(
		c.deps.DB, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		return fmt.Errorf("compose Bitcoin history canonical writer: %w", err)
	}
	// Bitcoin's own page writer, not the shared canonical one: it also tells the
	// UTXO lane it owes outpoints below its monotonic cursor, in the same
	// transaction. See historybackfill/bitcoin.PageWriter for what the shared
	// writer alone would leave unspendable.
	pageWriter, err := historybitcoin.NewPageWriter(writer)
	if err != nil {
		return fmt.Errorf("compose Bitcoin history page writer: %w", err)
	}
	store, err := historybackfill.NewSQLStore(c.deps.DB, pageWriter)
	if err != nil {
		return fmt.Errorf("compose Bitcoin history store: %w", err)
	}
	worker, err := historybackfill.NewWorker(store, registry, c.cfg.History)
	if err != nil {
		return fmt.Errorf("compose Bitcoin history worker: %w", err)
	}
	hook, err := historybackfill.NewActivationEnqueuer(historybitcoin.ActivationPlan(
		networkID, c.cfg.CheckpointMaximumAge, c.cfg.HistoryMaximumAttempts))
	if err != nil {
		return fmt.Errorf("compose Bitcoin history activation plan: %w", err)
	}
	// One rule for all five families: a task deadline that cannot outlast an
	// attempt plus the budget for recording its outcome is refused here, at
	// Provision, rather than clamped every cycle at runtime.
	taskTimeout, err := c.cfg.History.ResolveTaskTimeout(c.cfg.HistoryTaskTimeout)
	if err != nil {
		return fmt.Errorf("compose Bitcoin history task timeout: %w", err)
	}
	c.historyWorker, c.historyHook, c.historyNetworkID = worker, hook, networkID
	c.historyTaskTimeout = taskTimeout
	return nil
}

// ActivationHook freezes H and enqueues an H-bounded history job inside the
// wallet-allocation transaction, satisfying chains.ActivationHookProvider.
func (c *bitcoinChain) ActivationHook() walletallocation.ActivationHook {
	if c.bundle == nil || c.historyHook == nil {
		return nil
	}
	return c.historyHook
}

// historyTask is the bounded import loop. Nil when no history lane exists, so a
// deployment without one schedules nothing rather than polling an empty queue.
//
// It enrolls pre-cutover wallets as well as draining pages. Without that half,
// only wallets allocated after this runtime was switched on ever reach
// history_sync_status = 'completed', and every address that already existed is
// silently excluded from consolidation for the life of the deployment — which on
// Bitcoin means its coins are never swept into the treasury and therefore never
// spendable by any withdrawal.
func (c *bitcoinChain) historyTask() *tasks.Task {
	if c.historyWorker == nil || c.historyHook == nil || c.historyNetworkID == uuid.Nil {
		return nil
	}
	cycle := c.historyWorker.Config().PollPeriod
	networks := []uuid.UUID{c.historyNetworkID}
	return &tasks.Task{
		Name:       "canonical-bitcoin-history-" + c.historyNetworkID.String(),
		Timeout:    c.historyTaskTimeout,
		CycleDelay: &cycle,
		Do: func(ctx context.Context) error {
			return historybackfill.DrainWithEnrollment(
				ctx, c.deps.DB, c.historyHook, c.historyWorker,
				networks, c.enrollmentLimit())
		},
	}
}

// enrollmentLimit keeps the zero value usable: the env default only applies when
// the process loaded configuration, and a directly constructed chain must not
// silently enroll nothing.
func (c *bitcoinChain) enrollmentLimit() int {
	if c.cfg.ExistingWalletEnrollmentLimit > 0 {
		return c.cfg.ExistingWalletEnrollmentLimit
	}
	return 100
}

// buildSweepWorker composes the consolidation lane.
//
// It is a SEPARATE worker value from the withdrawal one, holding a signer that
// can spend deposit addresses. That separation is the safety boundary: the
// withdrawal worker's signer has no deposit keys and refuses every coin that is
// not the treasury, so a bug in the withdrawal path cannot reach a depositor's
// coins even by constructing the wrong plan.
func (c *bitcoinChain) buildSweepWorker(
	networkID uuid.UUID, node bitcoinoutbound.Caller,
) (*bitcoinoutbound.Worker, bitcoinoutbound.SweepNetwork, error) {
	var network bitcoinoutbound.SweepNetwork
	if !c.cfg.Sweep.Enabled {
		// A mainnet deployment that accepts withdrawals but never consolidates
		// cannot pay ANY of them. Withdrawals spend the treasury and nothing
		// else — prepare.go pins selection to the withdrawal's source address —
		// and deposits land on per-wallet addresses, so with no sweep the two
		// never meet.
		//
		// The failure that would otherwise follow is the worst shape available:
		// every withdrawal reports insufficient funds, which is exactly what an
		// empty wallet reports, while the money is sitting in the deployment's
		// own deposit addresses. Refusing at startup makes it a configuration
		// error instead of a support ticket about missing customer funds.
		//
		// Gated on the withdrawal lane rather than on mainnet alone: a
		// deposit-only deployment never needs to spend, and leaving its coins
		// where they landed is a cost decision that belongs to the operator.
		//
		// While G2 is open refuseMainnetBitcoinOutbound subsumes this arm — it
		// refuses the withdrawal lane on mainnet outright — but the rule it
		// states outlives that containment and must survive its removal.
		if c.cfg.Mode == config.ModeMainnet && c.cfg.Outbound.Enabled {
			return nil, network, errors.New(
				"mainnet Bitcoin withdrawals require BITCOIN_SWEEP_ENABLED=true: " +
					"withdrawals spend only the treasury, so without consolidation " +
					"every payout fails as insufficient funds while the deposits sit unspendable")
		}
		return nil, network, nil
	}
	if c.manager == nil {
		return nil, network, errors.New(
			"Bitcoin consolidation requires an initialized wallet manager")
	}
	store, err := bitcoinoutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, network, err
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, network, fmt.Errorf("load Bitcoin treasury wallet: %w", err)
	}
	addressType, err := parseBitcoinAddressType(c.cfg.AddressType)
	if err != nil {
		return nil, network, err
	}
	treasury, err := bitcoinoutbound.NewTreasurySigner(
		mainWallet.GetPrivateKey(), mainWallet.GetAddress().String(),
		c.network(), addressType, c.chainParams())
	if err != nil {
		return nil, network, err
	}
	signer, err := treasury.WithDepositKeys(&managerKeyResolver{manager: c.manager})
	if err != nil {
		return nil, network, err
	}
	broadcaster, err := bitcoinoutbound.NewNodeRPC(node)
	if err != nil {
		return nil, network, err
	}
	// The sweep prices against the SAME policy as withdrawals. A separate
	// ceiling would let a deployment consolidate at a rate it would refuse to
	// withdraw at, which is the wrong way round: a sweep can always wait.
	fees, err := bitcoinoutbound.NewPolicyFeeSource(broadcaster, bitcoinutxo.FeeRatePolicy{
		ConfirmationTarget: c.cfg.Outbound.ConfirmationTarget,
		MinimumSatPerVByte: c.cfg.Outbound.MinimumSatPerVByte,
		MaximumSatPerVByte: c.cfg.Outbound.MaximumSatPerVByte,
	})
	if err != nil {
		return nil, network, err
	}
	owner := c.cfg.Sweep.Owner
	if owner == "" {
		owner = "fiatless-bitcoin-sweep"
	}
	worker, err := bitcoinoutbound.NewWorker(store, broadcaster, fees, signer,
		bitcoinoutbound.WorkerConfig{
			Owner: owner, NetworkIDs: []uuid.UUID{networkID},
			LeaseDuration:     c.cfg.Sweep.LeaseDuration,
			CoinLeaseDuration: c.cfg.Sweep.CoinLeaseDuration,
			RetryDelay:        c.cfg.Sweep.RetryDelay,
			ProviderID:        "bitcoin-core-rpc",
		})
	if err != nil {
		return nil, network, err
	}
	assetID, err := c.nativeAssetID(networkID)
	if err != nil {
		return nil, network, err
	}
	network = bitcoinoutbound.SweepNetworkFor(
		networkID, assetID, mainWallet.GetAddress().String())
	return worker, network, nil
}

// nativeAssetID reads the network's canonical native asset, which a
// consolidation is denominated in.
func (c *bitcoinChain) nativeAssetID(networkID uuid.UUID) (uuid.UUID, error) {
	var assetID uuid.UUID
	err := c.deps.DB.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, networkID).Row().Scan(&assetID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("load the Bitcoin native asset: %w", err)
	}
	if assetID == uuid.Nil {
		return uuid.Nil, errors.New("canonical Bitcoin network has no native asset")
	}
	return assetID, nil
}

// managerKeyResolver derives a deposit address's key through the wallet manager,
// which stores each address's derivation index and re-derives from the mnemonic.
// No key is held anywhere but in the manager.
type managerKeyResolver struct{ manager *bitcoin.WalletManager }

var _ bitcoinoutbound.KeyResolver = (*managerKeyResolver)(nil)

func (r *managerKeyResolver) KeyFor(address string) (*btcec.PrivateKey, error) {
	wallet, err := r.manager.GetWallet(address)
	if err != nil {
		return nil, err
	}
	key := wallet.GetPrivateKey()
	if key == nil {
		return nil, fmt.Errorf("wallet %s has no private key", address)
	}
	return key, nil
}

// buildWithdrawalWorker binds the treasury key, the node's broadcast call and
// the fee policy to the durable outbound state machine. It returns (nil, nil)
// when Bitcoin withdrawals are switched off, which is the default and — while
// G2 is open — the only shape mainnet reaches: refuseMainnetBitcoinOutbound has
// already refused startup by here if the lane was asked for.
func (c *bitcoinChain) buildWithdrawalWorker(
	networkID uuid.UUID, node bitcoinoutbound.Caller,
) (*bitcoinoutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled {
		return nil, nil
	}
	if c.manager == nil {
		return nil, errors.New("Bitcoin withdrawals require an initialized wallet manager")
	}
	store, err := bitcoinoutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, err
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("load Bitcoin treasury wallet: %w", err)
	}
	addressType, err := parseBitcoinAddressType(c.cfg.AddressType)
	if err != nil {
		return nil, err
	}
	// The treasury address comes from the wallet, not from configuration: it is
	// what change returns to, and a mistyped address would send every
	// withdrawal's change somewhere unrecoverable with no error at all.
	signer, err := bitcoinoutbound.NewTreasurySigner(
		mainWallet.GetPrivateKey(), mainWallet.GetAddress().String(),
		c.network(), addressType, c.chainParams())
	if err != nil {
		return nil, err
	}
	broadcaster, err := bitcoinoutbound.NewNodeRPC(node)
	if err != nil {
		return nil, err
	}
	fees, err := bitcoinoutbound.NewPolicyFeeSource(broadcaster, bitcoinutxo.FeeRatePolicy{
		ConfirmationTarget: c.cfg.Outbound.ConfirmationTarget,
		MinimumSatPerVByte: c.cfg.Outbound.MinimumSatPerVByte,
		MaximumSatPerVByte: c.cfg.Outbound.MaximumSatPerVByte,
	})
	if err != nil {
		return nil, err
	}
	owner := c.cfg.Outbound.Owner
	if owner == "" {
		owner = "fiatless-bitcoin-outbound"
	}
	return bitcoinoutbound.NewWorker(store, broadcaster, fees, signer,
		bitcoinoutbound.WorkerConfig{
			Owner: owner, NetworkIDs: []uuid.UUID{networkID},
			LeaseDuration:     c.cfg.Outbound.LeaseDuration,
			CoinLeaseDuration: c.cfg.Outbound.CoinLeaseDuration,
			RetryDelay:        c.cfg.Outbound.RetryDelay,
			ProviderID:        "bitcoin-core-rpc",
		})
}

// Tasks returns the canonical runtime's loops plus UTXO ingestion. An
// unprovisioned runtime contributes none, so a partially composed chain can
// never half-run.
func (c *bitcoinChain) Tasks() []tasks.Task {
	if c.bundle == nil {
		return nil
	}
	out := c.bundle.Tasks()
	if c.ingester == nil {
		return out
	}
	cycle := c.cfg.UTXOIngestPollInterval
	networkID := c.bundle.NetworkID()
	out = append(out, tasks.Task{
		Name:    "bitcoin-utxo-ingest-" + networkID.String(),
		Timeout: c.cfg.UTXOIngestTimeout, CycleDelay: &cycle,
		Do: func(ctx context.Context) error {
			_, err := c.ingester.RunOnce(ctx)
			return err
		},
	})
	if history := c.historyTask(); history != nil {
		out = append(out, *history)
	}
	if c.withdrawalWorker != nil {
		out = append(out, c.withdrawalWorker.Tasks(c.cfg.Outbound)...)
	}
	if c.sweepWorker != nil {
		out = append(out, c.sweepWorker.SweepTasks(c.sweepNetwork, c.cfg.Sweep)...)
	}
	return out
}

// ValidateTasks proves that canonical mode owns Bitcoin's schedule exactly.
//
// The hazard it exists to catch is the legacy block parser still being scheduled
// beside the canonical scanner: both write deposits for the same network on
// different models, so any overlap double-counts real money. Tasks() already
// returns early when a bundle exists; this makes that a proof rather than a
// belief.
func (c *bitcoinChain) ValidateTasks(provided []tasks.Task) error {
	if !c.cfg.Canonical.Enabled {
		return nil
	}
	if c.bundle == nil {
		return errors.New("canonical Bitcoin runtime is not provisioned")
	}
	networkID := c.bundle.NetworkID().String()
	expected := canonicalScannerTasks("bitcoin", networkID)
	if c.ingester != nil {
		expected = append(expected, "bitcoin-utxo-ingest-"+networkID)
	}
	if history := c.historyTask(); history != nil {
		expected = append(expected, history.Name)
	}
	// Read from the lanes, never restated. See canonical_task_coverage.go for
	// what restating cost the Tron lane.
	if c.withdrawalWorker != nil {
		expected = append(expected, c.withdrawalWorker.TaskNames(c.cfg.Outbound)...)
	}
	if c.sweepWorker != nil {
		expected = append(expected, c.sweepWorker.SweepTaskNames(c.sweepNetwork, c.cfg.Sweep)...)
	}
	return validateCanonicalTaskCoverage("Bitcoin", provided, expected)
}

// PublicAssetCapabilities reports what THIS process composed for Bitcoin, which
// is the only thing the public API may admit money for.
//
// It reads composed values, never configuration: an operator switch that was
// refused — on mainnet both money lanes are, see refuseMainnetBitcoinOutbound —
// or a lane whose dependency is missing, must not be advertised.
//
// Both money lanes are additionally gated on the UTXO ingester because Tasks()
// is: without it neither lane is scheduled, and neither could do anything if it
// were — they spend a coin set only the ingester fills, so every request would
// report insufficient funds, which reads exactly like an empty wallet.
//
// Native is the only standard. Bitcoin has no token standard at all.
func (c *bitcoinChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil {
		return nil
	}
	spendable := c.ingester != nil
	return []repositories.RuntimeAssetCapability{{
		NetworkID:         constants.GetBitcoinBlockchainID(c.network()),
		Standard:          models.AssetStandardNative,
		AllowlistRevision: c.assetRevision,
		DepositEnabled:    true,
		WithdrawalEnabled: spendable && c.withdrawalWorker != nil,
		SweepEnabled:      spendable && c.sweepWorker != nil,
		// Bitcoin has exactly one asset and no per-asset policy JSON to disagree
		// with, so the key set is the native asset itself. Naming it explicitly
		// rather than leaving it empty is required: an empty set publishes nothing.
		SweepAssetKeys: []string{"native"},
	}}
}

var (
	_ PublicAssetCapabilityProvider = (*bitcoinChain)(nil)
	// The scheduler and the allocation store discover these by type assertion,
	// so a method that does not satisfy the interface is not a compile error —
	// it is a chain whose history jobs are silently never enqueued.
	_ ActivationHookProvider = (*bitcoinChain)(nil)
)

// canonicalReference is the CAIP-2 reference for the network this process runs.
//
// It is the truncated genesis block hash, and the runtime verifies it against
// the node before provisioning — so a mismatch here is caught rather than
// silently recorded as an immutable identity over another network's blocks.
func (c *bitcoinChain) canonicalReference() string {
	if c.network() == models.BitcoinMainnet {
		return bitcoinruntime.MainnetReference
	}
	return bitcoinruntime.SignetReference
}

// chainParams are the address-decoding parameters for this network. The UTXO
// ingester derives each coin's locking script from its address, and a coin
// decoded under the wrong network's parameters would be unspendable while still
// counting toward the balance.
func (c *bitcoinChain) chainParams() *chaincfg.Params {
	if c.network() == models.BitcoinMainnet {
		return &chaincfg.MainNetParams
	}
	return &chaincfg.SigNetParams
}

// signerBinding describes the custody identity this deployment signs Bitcoin
// with.
//
// The derivation scheme is not a constant here: BIP-86 produces taproot
// addresses, BIP-84 native segwit and BIP-44 legacy, and Init picks the
// generator from BITCOIN_WALLET_ADDRESS_TYPE. Recording the wrong one would
// claim a treasury was derived by a scheme that could not have produced it, so
// it is read from bitcoinKeyScheme — the same call Init derived with.
func (c *bitcoinChain) signerBinding() (*provisioning.SignerBinding, error) {
	if c.manager == nil {
		return nil, errors.New("Bitcoin custody binding requires an initialized wallet manager")
	}
	addressType, err := parseBitcoinAddressType(c.cfg.AddressType)
	if err != nil {
		return nil, err
	}
	scheme, _ := bitcoinKeyScheme(addressType, c.cfg.Mnemonic, c.cfg.Passphrase)
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("derive the Bitcoin treasury address: %w", err)
	}
	return &provisioning.SignerBinding{
		Profile:            localSignerProfile,
		DerivationScheme:   scheme,
		CoinType:           utils.BitcoinCoinType,
		MainAddress:        mainWallet.GetAddress().String(),
		MainDerivationPath: c.manager.MainDerivationPath(),
		Mainnet:            c.cfg.Mode == config.ModeMainnet,
		ChangeReason:       "initial Bitcoin custody binding",
	}, nil
}
