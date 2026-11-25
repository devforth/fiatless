package chains

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/btcsuite/btcd/chaincfg/v2"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/google/uuid"

	"fiatless/internal/bitcoinoutbound"
	"fiatless/internal/bitcoinutxo"
	bitcoinsync "fiatless/internal/chainsync/bitcoin"
	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/depositrecon"
	depositreaders "fiatless/internal/depositrecon/readers"
	historybitcoin "fiatless/internal/historybackfill/bitcoin"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"
	"fiatless/internal/wallets/bitcoin"
	btc_address "fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type bitcoinConfig struct {
	// No env tag: the root config owns MODE.
	Mode        config.Mode
	Mnemonic    string `env:"BITCOIN_WALLET_MNEMONIC"`
	Passphrase  string `env:"BITCOIN_WALLET_PASSPHRASE"`
	NodeUrl     string `env:"BITCOIN_NODE_URL"`
	AddressType string `env:"BITCOIN_WALLET_ADDRESS_TYPE, default=p2tr"`

	// Own node required: the canonical lane reads blocks at verbosity 3, which no public endpoint offers.
	NodeUser     string `env:"BITCOIN_NODE_USER"`
	NodePassword string `env:"BITCOIN_NODE_PASSWORD"`

	Canonical bitcoinruntime.Config

	Outbound bitcoinoutbound.TaskConfig

	// Empty means Blockstream's public mainnet Esplora, which mainnet refuses; point it at an Esplora over the node.
	HistoryIndexURL string  `env:"BITCOIN_HISTORY_INDEX_URL"`
	HistoryIndexRPS float64 `env:"BITCOIN_HISTORY_INDEX_RPS, default=2"`

	Sweep bitcoinoutbound.SweepSettings
}

type bitcoinChain struct {
	cfg     bitcoinConfig
	manager *bitcoin.WalletManager
	deps    Deps

	bundle           *bitcoinruntime.Bundle
	ingester         *bitcoinutxo.Ingester
	readNode         *bitcoinsync.NodeClient
	withdrawalWorker *bitcoinoutbound.Worker
	sweepWorker      *bitcoinoutbound.Worker
	sweepNetwork     bitcoinoutbound.SweepNetwork
	// The history walk's index, which the deposit reconciliation reads balances from too.
	esplora *historybitcoin.EsploraDiscovery

	assetRevision int64

	// Set when the bound treasury is not this seed's: no address, payout or sweep, named on /readyz.
	halt *provisioning.TreasuryHalt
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
	if err := c.seed().refusal(c.cfg.Mode); err != nil {
		return false, err
	}
	c.deps = d

	if err := c.newManager(d.Repos); err != nil {
		return false, err
	}
	signer, err := c.signerBinding()
	if err != nil {
		return false, err
	}
	// Before the custody root: a seed or address type that derives another treasury must not write a second one.
	c.halt, err = treasuryHalt(d.Context, d.DB, bitcoinruntime.Namespace+":"+c.canonicalReference(),
		constants.GetBitcoinBlockchainID(c.network()), signer, c.seed())
	if err != nil {
		return false, err
	}
	if c.halt == nil {
		if err := c.manager.Init(); err != nil {
			return false, fmt.Errorf("initialize bitcoin wallet manager: %w", c.seed().custodyRoot(err))
		}
	}
	return true, nil
}

func (c *bitcoinChain) newManager(repos *repositories.Repositories) error {
	addressType, err := parseBitcoinAddressType(c.cfg.AddressType)
	if err != nil {
		return err
	}
	_, keyGen := bitcoinKeyScheme(addressType, c.cfg.Mnemonic, c.cfg.Passphrase)
	c.manager = bitcoin.NewWalletManager(keyGen, repos, c.network(), addressType)
	return nil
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

// Covers exactly the signable set, so no one can request a deposit address this deployment cannot spend.
func externalBitcoinAddressType(addressType btc_address.BitcoinAddressType) (string, error) {
	switch addressType {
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

const bitcoinWalletAddressTypes = "p2tr, p2wpkh, p2sh"

func parseBitcoinAddressType(s string) (btc_address.BitcoinAddressType, error) {
	normalized := strings.ToLower(strings.TrimSpace(s))
	var parsed btc_address.BitcoinAddressType
	switch normalized {
	case "p2tr":
		parsed = btc_address.P2TR
	case "p2wpkh":
		parsed = btc_address.P2WPKH
	case "p2sh":
		parsed = btc_address.P2SH
	case "p2pkh":
		return 0, fmt.Errorf("BITCOIN_WALLET_ADDRESS_TYPE p2pkh is refused: a legacy signature does not commit to its "+
			"coin's amount, so a node that understates a coin would make the treasury pay the difference as fee. Set "+
			"one of %s and recreate the api; payouts to legacy addresses are unchanged (see BITCOIN_WALLET_ADDRESS_TYPE "+
			"in .env.example)", bitcoinWalletAddressTypes)
	default:
		// Never echoed: a value pasted here by mistake may be a key.
		return 0, fmt.Errorf("invalid bitcoin address type in BITCOIN_WALLET_ADDRESS_TYPE: set one of %s and "+
			"recreate the api with the new environment", bitcoinWalletAddressTypes)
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

// Recorded in the immutable custody binding: a wrong scheme is a permanently wrong recovery procedure.
func bitcoinKeyScheme(
	addressType btc_address.BitcoinAddressType, mnemonic, passphrase string,
) (string, *wallet.BIPKeyGenerator) {
	switch addressType {
	case btc_address.P2TR:
		return "bip86", wallet.NewBIP86KeyGenerator(mnemonic, passphrase)
	case btc_address.P2SH:
		return "bip49", wallet.NewBIP49KeyGenerator(mnemonic, passphrase)
	default:
		return "bip84", wallet.NewBIP84KeyGenerator(mnemonic, passphrase)
	}
}

// Runs before the runtime composes: provisioning writes sweep_enabled, and a later refusal would leave it advertising a refused lane.
func refuseMainnetBitcoinOutbound(cfg bitcoinConfig) error {
	if cfg.Mode != config.ModeMainnet {
		return nil
	}
	if cfg.Outbound.Enabled {
		return refuseUnacceptedMainnetLane("BITCOIN_OUTBOUND_ENABLED", "Bitcoin", "signet")
	}
	if cfg.Sweep.Enabled {
		return refuseUnacceptedMainnetLane("BITCOIN_SWEEP_ENABLED", "Bitcoin", "signet")
	}
	return nil
}

func (c *bitcoinChain) Provision(ctx context.Context) error {
	if err := refuseMainnetBitcoinOutbound(c.cfg); err != nil {
		return err
	}
	if c.cfg.Mode == config.ModeMainnet && strings.TrimSpace(c.cfg.HistoryIndexURL) == "" {
		return errors.New("mainnet Bitcoin requires BITCOIN_HISTORY_INDEX_URL: left empty, wallet history would ask " +
			"Blockstream's public Esplora about every deposit address this install owns. Set it to an " +
			"Esplora-compatible endpoint you run over your own node, then recreate the api with the new environment")
	}
	if strings.TrimSpace(c.cfg.HistoryIndexURL) != "" {
		if err := nodeURLGate(c.cfg.Mode, "BITCOIN_HISTORY_INDEX_URL", c.cfg.HistoryIndexURL); err != nil {
			return err
		}
	}
	if err := nodeURLGate(c.cfg.Mode, "BITCOIN_NODE_URL", c.cfg.NodeUrl); err != nil {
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
	if c.halt != nil {
		signer = nil
	}
	// Before the first loader composes; compared with the read after the last one (pinAssetRevision).
	revisionBefore, err := newestActivatedAllowlistRevision(
		ctx, c.deps.DB, constants.GetBitcoinBlockchainID(c.network()))
	if err != nil {
		return err
	}
	discovery, err := c.historyDiscovery()
	if err != nil {
		return err
	}
	bundle, err := bitcoinruntime.New(c.deps.DB, node, bitcoinruntime.Network{
		BlockchainID: constants.GetBitcoinBlockchainID(c.network()),
		Reference:    c.canonicalReference(),
		Signer:       signer,
		// Bitcoin's lane selects from bitcoin_utxos and never reads this; it is set so the database describes the deployment.
		SweepEnabled:     c.cfg.Sweep.Enabled,
		HistoryDiscovery: discovery,
	}, config)
	if err != nil {
		return fmt.Errorf("compose canonical Bitcoin runtime: %w", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		return fmt.Errorf("provision canonical Bitcoin runtime: %w", err)
	}

	ingester, err := bitcoinutxo.NewIngester(
		c.deps.DB, bundle.NetworkID(), c.chainParams(), bitcoinutxo.IngestConfig{})
	if err != nil {
		return fmt.Errorf("compose Bitcoin UTXO ingester: %w", err)
	}
	c.bundle, c.ingester = bundle, ingester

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

	revisionAfter, err := newestActivatedAllowlistRevision(ctx, c.deps.DB, bundle.NetworkID())
	if err != nil {
		return err
	}
	pinned, err := pinAssetRevision("Bitcoin", revisionBefore, revisionAfter)
	if err != nil {
		return err
	}
	c.assetRevision = pinned
	c.readNode, c.esplora = node, discovery
	return nil
}

// Core has no address index, so Esplora finds the blocks; their contents come from the node, never the index.
func (c *bitcoinChain) historyDiscovery() (*historybitcoin.EsploraDiscovery, error) {
	discovery, err := historybitcoin.NewEsploraDiscovery(c.cfg.HistoryIndexURL, c.cfg.HistoryIndexRPS)
	if err != nil {
		return nil, fmt.Errorf("compose Bitcoin history discovery: %w", err)
	}
	return discovery, nil
}

func (c *bitcoinChain) ActivationHook() walletallocation.ActivationHook {
	if c.bundle == nil {
		return nil
	}
	return c.bundle.ActivationHook()
}

// A separate worker: the withdrawal signer holds no deposit keys, so its bugs cannot reach depositors' coins.
func (c *bitcoinChain) buildSweepWorker(
	networkID uuid.UUID, node bitcoinoutbound.Caller,
) (*bitcoinoutbound.Worker, bitcoinoutbound.SweepNetwork, error) {
	var network bitcoinoutbound.SweepNetwork
	if c.halt != nil {
		return nil, network, nil
	}
	if !c.cfg.Sweep.Enabled {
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
	// The withdrawal fee policy on purpose: a separate ceiling would consolidate at a rate withdrawals refuse.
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

// Re-derives each key through the wallet manager; no key is held anywhere else.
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

func (c *bitcoinChain) buildWithdrawalWorker(
	networkID uuid.UUID, node bitcoinoutbound.Caller,
) (*bitcoinoutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled || c.halt != nil {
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
	// From the wallet, never configuration: change returns here, so a typo would lose every change output.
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
	if history := c.bundle.HistoryTask(); history != nil {
		out = append(out, *history)
	}
	if c.esplora != nil {
		out = append(out, depositrecon.Task(c.deps.DB, networkID, depositreaders.Bitcoin(c.esplora)))
	}
	if c.withdrawalWorker != nil {
		out = append(out, c.withdrawalWorker.Tasks(c.cfg.Outbound)...)
	}
	if c.sweepWorker != nil {
		out = append(out, c.sweepWorker.SweepTasks(c.sweepNetwork, c.cfg.Sweep)...)
	}
	return out
}

func (c *bitcoinChain) ValidateTasks(provided []tasks.Task) error {
	if c.bundle == nil {
		return errors.New("canonical Bitcoin runtime is not provisioned")
	}
	networkID := c.bundle.NetworkID().String()
	expected := canonicalScannerTasks("bitcoin", networkID)
	if c.ingester != nil {
		expected = append(expected, "bitcoin-utxo-ingest-"+networkID)
	}
	if history := c.bundle.HistoryTask(); history != nil {
		expected = append(expected, history.Name)
	}
	if c.ingester != nil && c.esplora != nil {
		expected = append(expected, depositrecon.TaskName(c.bundle.NetworkID()))
	}
	// The lanes name their own loops; restating them here is how one goes missing.
	if c.withdrawalWorker != nil {
		expected = append(expected, c.withdrawalWorker.TaskNames(c.cfg.Outbound)...)
	}
	if c.sweepWorker != nil {
		expected = append(expected, c.sweepWorker.SweepTaskNames(c.sweepNetwork, c.cfg.Sweep)...)
	}
	return validateCanonicalTaskCoverage("Bitcoin", provided, expected)
}

func (c *bitcoinChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	// Zero means the pin was refused (a split process): advertise nothing.
	if c.bundle == nil || c.assetRevision == 0 {
		return nil
	}
	spendable := c.ingester != nil
	return []repositories.RuntimeAssetCapability{{
		NetworkID:         constants.GetBitcoinBlockchainID(c.network()),
		Standard:          models.AssetStandardNative,
		AllowlistRevision: c.assetRevision,
		// The scanner follows the checkpoint's revision; the public API must read the same one.
		LiveRevision:      c.bundle.Revision,
		DepositEnabled:    c.halt == nil,
		WithdrawalEnabled: spendable && c.withdrawalWorker != nil,
		SweepEnabled:      spendable && c.sweepWorker != nil,
		// One asset, no policy rows: the key set is "native", and an empty set would publish nothing.
		SweepAssetKeys: func() []string {
			if c.sweepWorker.AutoSweepOff() {
				return nil
			}
			return []string{"native"}
		},
	}}
}

func (c *bitcoinChain) LiveRevisions() map[uuid.UUID]func() int64 {
	if c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]func() int64{c.bundle.NetworkID(): c.bundle.Revision}
}

// Sweep now: the lane's own open, past the network's auto sweep switch.
type bitcoinSweepOpener struct {
	worker  *bitcoinoutbound.Worker
	network bitcoinoutbound.SweepNetwork
}

func (o bitcoinSweepOpener) QueueSessionsNow(ctx context.Context, networkID uuid.UUID) error {
	if networkID != o.network.BlockchainID {
		return bitcoinoutbound.ErrInvalidWorker
	}
	return o.worker.OpenSweepNow(ctx, o.network)
}

func (c *bitcoinChain) SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener {
	if c.sweepWorker == nil {
		return nil
	}
	return map[uuid.UUID]SweepSessionOpener{
		c.sweepNetwork.BlockchainID: bitcoinSweepOpener{worker: c.sweepWorker, network: c.sweepNetwork},
	}
}

// BITCOIN_SWEEP_MINIMUM_SAT, as the console shows a policy's minimum.
func (c *bitcoinChain) SweepMinimums() map[uuid.UUID]string {
	if c.sweepWorker == nil {
		return nil
	}
	minimum, err := ledger.ExactAmountFromAtomic(big.NewInt(c.cfg.Sweep.MinimumSweepSat), 8)
	if err != nil {
		return nil
	}
	return map[uuid.UUID]string{c.sweepNetwork.BlockchainID: minimum.String()}
}

func (c *bitcoinChain) TreasuryHalts() []provisioning.TreasuryHalt { return haltList(c.halt) }

var (
	_ SweepSessionOpenerProvider    = (*bitcoinChain)(nil)
	_ SweepMinimumProvider          = (*bitcoinChain)(nil)
	_ PublicAssetCapabilityProvider = (*bitcoinChain)(nil)
	_ ActivationHookProvider        = (*bitcoinChain)(nil)
	_ LiveRevisionProvider          = (*bitcoinChain)(nil)
	_ TreasuryHaltReporter          = (*bitcoinChain)(nil)
)

func (c *bitcoinChain) canonicalReference() string {
	if c.network() == models.BitcoinMainnet {
		return bitcoinruntime.MainnetReference
	}
	return bitcoinruntime.SignetReference
}

// A coin decoded under the wrong network's parameters is unspendable yet still counts toward the balance.
func (c *bitcoinChain) chainParams() *chaincfg.Params {
	if c.network() == models.BitcoinMainnet {
		return &chaincfg.MainNetParams
	}
	return &chaincfg.SigNetParams
}

// The scheme comes from bitcoinKeyScheme, the call Init derived with; any other would misstate the treasury.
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
		ChangeReason:       "initial Bitcoin custody binding",
	}, nil
}
