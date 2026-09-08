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
	"fiatless/internal/routes"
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
	// Mode is injected from config.Config; it has no env tag.
	Mode        config.Mode
	Mnemonic    string  `env:"BITCOIN_WALLET_MNEMONIC"`
	Passphrase  string  `env:"BITCOIN_WALLET_PASSPHRASE"`
	NodeUrl     string  `env:"BITCOIN_NODE_URL"`
	RPS         float64 `env:"BITCOIN_RPS, default=10"`
	AddressType string  `env:"BITCOIN_WALLET_ADDRESS_TYPE, default=p2tr"`

	// Bitcoin Core's JSON-RPC is authenticated; the canonical lane reads blocks
	// at verbosity 3, which no public endpoint offers.
	NodeUser     string `env:"BITCOIN_NODE_USER"`
	NodePassword string `env:"BITCOIN_NODE_PASSWORD"`

	// Canonical is the only thing that ingests Bitcoin; switching it off is refused.
	Canonical bitcoinruntime.Config

	// Outbound is composed only alongside the canonical runtime and its UTXO
	// ingester: the lane spends coins those two materialise, and without them
	// every withdrawal reports insufficient funds. Refused on mainnet; see
	// refuseMainnetBitcoinOutbound.
	Outbound bitcoinoutbound.TaskConfig

	// HistoryIndexURL is the Esplora instance the history lane discovers block
	// heights from. Empty means Blockstream's public mainnet endpoint; point it
	// at this deployment's own Esplora indexing the node the scanner reads.
	HistoryIndexURL string  `env:"BITCOIN_HISTORY_INDEX_URL"`
	HistoryIndexRPS float64 `env:"BITCOIN_HISTORY_INDEX_RPS, default=2"`

	// HistoryMaximumAttempts is the retry budget of one wallet's history job;
	// past it the wallet is marked failed.
	HistoryMaximumAttempts int `env:"BITCOIN_HISTORY_MAXIMUM_ATTEMPTS, default=10"`
	History                historybackfill.Config

	// Sweep consolidates deposit-address coins into the treasury; refused on
	// mainnet by the same containment as Outbound. Bitcoin withdrawals spend the
	// treasury and nothing else, so without consolidation deposits are never payable.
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
	// withdrawalWorker and sweepWorker share a signer, node and fee source; the
	// sweep's signer is the same value with deposit keys.
	withdrawalWorker *bitcoinoutbound.Worker
	sweepWorker      *bitcoinoutbound.Worker
	sweepNetwork     bitcoinoutbound.SweepNetwork

	// The bounded history lane, assigned together in Provision after the
	// canonical runtime provisions: a history job's boundary is that checkpoint.
	historyWorker      *historybackfill.Worker
	historyHook        *historybackfill.ActivationEnqueuer
	historyNetworkID   uuid.UUID
	historyTaskTimeout time.Duration

	// assetRevision is the allowlist revision every decoder this process
	// composed is pinned to; see pinAssetRevision.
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

func (c *bitcoinChain) RegisterRoutes(router *routes.Router) {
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
// covers exactly the signable set, so nobody can request a deposit address this
// deployment could never spend.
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

// parseBitcoinAddressType resolves BITCOIN_WALLET_ADDRESS_TYPE. It must not
// return a type the withdrawal signer cannot unlock: deposits would be credited
// against coins no payout could move. address.Signable is that boundary.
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

// bitcoinKeyScheme is the BIP a wallet type's addresses are derived under, with
// the generator that produces them. The scheme is what the immutable custody
// binding records: a P2PKH address at a BIP-84 path is not what any standard
// wallet reconstructs from the mnemonic, so a wrong scheme is a permanently
// wrong recovery procedure.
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

// refuseMainnetBitcoinOutbound contains the two Bitcoin money-state defects
// with no recovery path yet (G2 in docs/V1-DEFINITION-OF-DONE.md): both strand
// real money with no safe forward move. It runs before the runtime is composed
// because Bitcoin's provisioning writes the native asset's sweep_enabled flag,
// and a later refusal would leave the database advertising a lane this process
// refused to run. Deposit ingestion is untouched.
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

// Provision composes and provisions the canonical Bitcoin runtime. It runs
// after Init and before any worker starts, and is idempotent. Fail-closed: an
// unprovisionable runtime aborts startup rather than running with no ingestion.
func (c *bitcoinChain) Provision(ctx context.Context) error {
	if !c.cfg.Canonical.Enabled {
		return requireCanonical(
			"Bitcoin", c.cfg.Canonical.Enabled, "BITCOIN_CANONICAL_ENABLED")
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
	// Read before the first loader composes; every lane selects its assets
	// between this read and the one at the end of Provision.
	revisionBefore, err := newestActivatedAllowlistRevision(
		ctx, c.deps.DB, constants.GetBitcoinBlockchainID(c.network()))
	if err != nil {
		return err
	}
	bundle, err := bitcoinruntime.New(c.deps.DB, node, bitcoinruntime.Network{
		BlockchainID: constants.GetBitcoinBlockchainID(c.network()),
		Reference:    c.canonicalReference(),
		Signer:       signer,
		// Bitcoin's consolidation lane selects from bitcoin_utxos rather than
		// consulting sweep_enabled, but the flag is set so the database
		// describes what the deployment does.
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

	// The UTXO ingester reads the rows the canonical runtime writes. Without it
	// nothing mints a coin and every withdrawal reports insufficient funds.
	ingester, err := bitcoinutxo.NewIngester(
		c.deps.DB, bundle.NetworkID(), c.chainParams(), bitcoinutxo.IngestConfig{})
	if err != nil {
		return fmt.Errorf("compose Bitcoin UTXO ingester: %w", err)
	}
	c.bundle, c.ingester = bundle, ingester

	// The same node client the scanner reads through: authenticated,
	// size-bounded and context-honouring.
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

// composeHistory builds the bounded wallet history lane. It is not optional:
// every consolidation query requires history_sync_status = 'completed', and
// Bitcoin withdrawals spend only the treasury, so a network with no history
// lane can pay out nothing. Esplora is asked only WHICH blocks touched an
// address (Core has no address index); their contents are read through the
// scanner's own node client and decoder, so the index cannot describe a
// satoshi that reaches the ledger.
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
	// The decoder comes from the activated allowlist revision, exactly as the
	// scanner's does; anything else would attribute a block's effects differently.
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
	// AddressExact must match the runtime writer's mode: base58check is
	// mixed-case and bech32 checksums over the lowercase form, so folding either
	// would credit different wallets for the same output.
	writer, err := canonical.NewWriter(
		c.deps.DB, canonical.WithAddressMode(networkID, canonical.AddressExact))
	if err != nil {
		return fmt.Errorf("compose Bitcoin history canonical writer: %w", err)
	}
	// Bitcoin's own page writer: it also tells the UTXO lane it owes outpoints
	// below its monotonic cursor, in the same transaction.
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
		networkID, historyCheckpointMaximumAge, c.cfg.HistoryMaximumAttempts))
	if err != nil {
		return fmt.Errorf("compose Bitcoin history activation plan: %w", err)
	}
	// The task deadline is the attempt timeout plus the budget for recording its outcome.
	taskTimeout, err := c.cfg.History.ResolveTaskTimeout(0)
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

// historyTask is the bounded import loop; nil when no history lane exists. It
// also enrolls pre-cutover wallets: without that, only wallets allocated after
// this runtime was switched on ever reach 'completed', and on Bitcoin an
// unswept coin is never spendable by any withdrawal.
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

func (c *bitcoinChain) enrollmentLimit() int { return existingWalletEnrollmentLimit }

// buildSweepWorker composes the consolidation lane as a separate worker holding
// a signer that can spend deposit addresses. The withdrawal worker's signer has
// no deposit keys, so a bug in the withdrawal path cannot reach a depositor's coins.
func (c *bitcoinChain) buildSweepWorker(
	networkID uuid.UUID, node bitcoinoutbound.Caller,
) (*bitcoinoutbound.Worker, bitcoinoutbound.SweepNetwork, error) {
	var network bitcoinoutbound.SweepNetwork
	if !c.cfg.Sweep.Enabled {
		// Withdrawals spend only the treasury and deposits land on per-wallet
		// addresses, so a mainnet deployment that accepts withdrawals but never
		// consolidates cannot pay any of them, and reports insufficient funds
		// exactly as an empty wallet would. A deposit-only deployment never
		// needs to spend.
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
	if err := tasks.ValidatePollInterval(
		"BITCOIN_SWEEP_POLL_INTERVAL", c.cfg.Sweep.PollInterval); err != nil {
		return nil, network, err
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
	// The sweep prices against the same policy as withdrawals; a separate
	// ceiling would let it consolidate at a rate it would refuse to withdraw at.
	fees, err := bitcoinoutbound.NewPolicyFeeSource(broadcaster, bitcoinutxo.FeeRatePolicy{
		ConfirmationTarget: c.cfg.Outbound.ConfirmationTarget,
		MinimumSatPerVByte: c.cfg.Outbound.MinimumSatPerVByte,
		MaximumSatPerVByte: c.cfg.Outbound.MaximumSatPerVByte,
	})
	if err != nil {
		return nil, network, err
	}
	worker, err := bitcoinoutbound.NewWorker(store, broadcaster, fees, signer,
		c.cfg.Sweep.SweepWorkerConfig(networkID))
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

// nativeAssetID reads the network's native asset, which a consolidation is denominated in.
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

// managerKeyResolver re-derives a deposit address's key through the wallet
// manager from its stored derivation index; no key is held anywhere else.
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
// the fee policy to the durable outbound state machine; (nil, nil) when switched off.
func (c *bitcoinChain) buildWithdrawalWorker(
	networkID uuid.UUID, node bitcoinoutbound.Caller,
) (*bitcoinoutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled {
		return nil, nil
	}
	if c.manager == nil {
		return nil, errors.New("Bitcoin withdrawals require an initialized wallet manager")
	}
	if err := tasks.ValidatePollInterval(
		"BITCOIN_OUTBOUND_POLL_INTERVAL", c.cfg.Outbound.PollInterval); err != nil {
		return nil, err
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
	// The treasury address comes from the wallet, not configuration: it is what
	// change returns to, and a mistyped one would lose every withdrawal's change silently.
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
	return bitcoinoutbound.NewWorker(store, broadcaster, fees, signer,
		c.cfg.Outbound.WorkerConfig(networkID))
}

// Tasks returns the canonical runtime's loops plus UTXO ingestion; an
// unprovisioned runtime contributes none.
func (c *bitcoinChain) Tasks() []tasks.Task {
	if c.bundle == nil {
		return nil
	}
	out := c.bundle.Tasks()
	if c.ingester == nil {
		return out
	}
	cycle := bitcoinUTXOIngestPollInterval
	networkID := c.bundle.NetworkID()
	out = append(out, tasks.Task{
		Name:    "bitcoin-utxo-ingest-" + networkID.String(),
		Timeout: bitcoinUTXOIngestTimeout, CycleDelay: &cycle,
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

// ValidateTasks proves canonical mode owns Bitcoin's schedule exactly: an
// unexpected loop double-counts money, a missing one stalls silently.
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
	// Read from the lanes, never restated; see canonical_task_coverage.go.
	if c.withdrawalWorker != nil {
		expected = append(expected, c.withdrawalWorker.TaskNames(c.cfg.Outbound)...)
	}
	if c.sweepWorker != nil {
		expected = append(expected, c.sweepWorker.SweepTaskNames(c.sweepNetwork, c.cfg.Sweep)...)
	}
	return validateCanonicalTaskCoverage("Bitcoin", provided, expected)
}

// PublicAssetCapabilities reports what this process composed, never
// configuration. Both money lanes are additionally gated on the UTXO ingester
// because Tasks() is: they spend a coin set only the ingester fills. Native is
// the only standard.
func (c *bitcoinChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	// A startup that refused to pin a revision composed a split process; it
	// advertises nothing, whatever its scanner has since adopted.
	if c.bundle == nil || c.assetRevision == 0 {
		return nil
	}
	spendable := c.ingester != nil
	return []repositories.RuntimeAssetCapability{{
		NetworkID:         constants.GetBitcoinBlockchainID(c.network()),
		Standard:          models.AssetStandardNative,
		AllowlistRevision: c.assetRevision,
		// Bitcoin has no tokens to admit, but the scanner follows the
		// checkpoint's revision like every other, and the public API must
		// read the same one.
		LiveRevision:      c.bundle.Revision,
		DepositEnabled:    true,
		WithdrawalEnabled: spendable && c.withdrawalWorker != nil,
		SweepEnabled:      spendable && c.sweepWorker != nil,
		// Bitcoin has one asset and no policy JSON to disagree with, so the key
		// set is the native asset; an empty set publishes nothing.
		SweepAssetKeys: []string{"native"},
	}}
}

// LiveRevisions hands the console the scanner's current allowlist revision.
// Bitcoin has no describer: there is no token to list.
func (c *bitcoinChain) LiveRevisions() map[uuid.UUID]func() int64 {
	if c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]func() int64{c.bundle.NetworkID(): c.bundle.Revision}
}

var (
	_ PublicAssetCapabilityProvider = (*bitcoinChain)(nil)
	// Discovered by type assertion, so a method that does not satisfy the
	// interface is a chain whose history jobs are silently never enqueued.
	_ ActivationHookProvider = (*bitcoinChain)(nil)
	_ LiveRevisionProvider   = (*bitcoinChain)(nil)
)

// canonicalReference is the CAIP-2 reference (truncated genesis hash); the
// runtime verifies it against the node before provisioning.
func (c *bitcoinChain) canonicalReference() string {
	if c.network() == models.BitcoinMainnet {
		return bitcoinruntime.MainnetReference
	}
	return bitcoinruntime.SignetReference
}

// chainParams are the address-decoding parameters; a coin decoded under the
// wrong network's parameters is unspendable while still counting toward the balance.
func (c *bitcoinChain) chainParams() *chaincfg.Params {
	if c.network() == models.BitcoinMainnet {
		return &chaincfg.MainNetParams
	}
	return &chaincfg.SigNetParams
}

// signerBinding is the custody identity this deployment signs Bitcoin with. The
// derivation scheme is read from bitcoinKeyScheme, the same call Init derived
// with; recording another would claim a scheme that could not have produced
// the treasury.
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
