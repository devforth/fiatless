package chains

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	solana_rpc "github.com/gagliardetto/solana-go/rpc"

	"fiatless/internal/chainsync/provisioning"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	solana_routes "fiatless/internal/routes/solana"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/tasks"
	"fiatless/internal/walletallocation"
	"fiatless/internal/wallets/solana"
	solana_client "fiatless/pkg/blockchains/solana/client"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type solanaConfig struct {
	// Mode is injected from config.Config before any network-derived value is
	// read. It deliberately has no env tag: MODE has one process-wide owner.
	Mode       config.Mode
	Mnemonic   string `env:"SOLANA_WALLET_MNEMONIC"`
	Passphrase string `env:"SOLANA_WALLET_PASSPHRASE"`
	// NodeUrl has no static default: the right public endpoint depends on
	// MODE, so it is resolved per network in nodeURL().
	NodeUrl string  `env:"SOLANA_NODE_URL"`
	RPS     float64 `env:"SOLANA_RPS, default=10"`

	// Canonical Solana runtime (internal/chainsync/solana/runtime). Default OFF.
	// When enabled the chain composes the canonical live/confirmation/watchdog
	// lane over the shared machinery in chainsync/scan, and the legacy
	// transactions task must not also run: two writers on one network
	// double-count.
	Canonical solanaruntime.Config

	// Outbound is the durable withdrawal execution lane
	// (internal/solanaoutbound). Default OFF, and only composed alongside the
	// canonical runtime — the lane's recovery step requires a fresh canonical
	// checkpoint before it will call a transaction dead, so without that runtime
	// no withdrawal could ever be retried.
	Outbound solanaoutbound.TaskConfig
}

type solanaChain struct {
	cfg     solanaConfig
	manager *solana.WalletManager
	deps    Deps

	// bundle is the composed canonical runtime, non-nil only after a successful
	// Provision.
	bundle *solanaruntime.Bundle
	// withdrawalWorker is the outbound lane, non-nil only when it is switched on.
	withdrawalWorker *solanaoutbound.Worker
}

// Provision composes and provisions the canonical Solana runtime when
// SOLANA_CANONICAL_ENABLED is set. It runs after Init and before any worker
// starts, satisfying chains.Provisioner, and is idempotent.
//
// Fail-closed: a configured-but-unprovisionable runtime aborts startup rather
// than falling back to the legacy task, because the two disagree about what a
// deposit is and running both would double-count.
func (c *solanaChain) Provision(ctx context.Context) error {
	if !c.cfg.Canonical.Enabled {
		return requireCanonicalOnMainnet(
			"Solana", c.cfg.Mode, c.cfg.Canonical.Enabled, "SOLANA_CANONICAL_ENABLED")
	}
	config := c.cfg.Canonical
	if config.Owner == "" {
		config.Owner = "fiatless-solana"
	}
	signer, err := c.signerBinding()
	if err != nil {
		return err
	}
	bundle, err := solanaruntime.New(
		c.deps.DB, solana_rpc.New(c.nodeURL()), solanaruntime.Network{
			BlockchainID: constants.GetSolanaBlockchainID(c.network()),
			Reference:    c.canonicalReference(),
			Signer:       signer,
			// No consolidation lane exists for Solana, so the capability stays
			// false rather than describing one that cannot run.
			SweepEnabled: false,
		}, config)
	if err != nil {
		return fmt.Errorf("compose canonical Solana runtime: %w", err)
	}
	if bundle == nil {
		return nil
	}
	if err := bundle.Provision(ctx); err != nil {
		return fmt.Errorf("provision canonical Solana runtime: %w", err)
	}
	c.bundle = bundle

	worker, err := c.buildWithdrawalWorker(bundle.NetworkID())
	if err != nil {
		return fmt.Errorf("compose Solana withdrawal worker: %w", err)
	}
	c.withdrawalWorker = worker
	return nil
}

// buildWithdrawalWorker binds the treasury key and the cluster's send call to
// the durable outbound state machine. It returns (nil, nil) when Solana
// withdrawals are switched off, which is the default.
//
// Mainnet is refused OUTRIGHT while the lane's A0 defects stand (see
// docs/V1-DEFINITION-OF-DONE.md): ambiguous-send recovery gates on scanner
// wall-clock freshness rather than the intent's blockhash horizon, which is a
// double-pay path, and no consolidation lane funds the treasury the lane
// spends from. Deposit-only mainnet is allowed — leaving coins where they
// landed costs the operator, never the customer. The refusal is removed in
// the same commit that completes Solana's A0/A3 work.
func (c *solanaChain) buildWithdrawalWorker(networkID uuid.UUID) (*solanaoutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled {
		return nil, nil
	}
	if c.cfg.Mode == config.ModeMainnet {
		return nil, errors.New(
			"SOLANA_OUTBOUND_ENABLED=true is refused on mainnet: ambiguous-send " +
				"recovery can double-pay (wall-clock freshness instead of a blockhash-horizon " +
				"absence proof) and no consolidation lane funds the treasury; mainnet Solana " +
				"runs deposit-only until the A0/A3 items in docs/V1-DEFINITION-OF-DONE.md land")
	}
	if c.manager == nil {
		return nil, errors.New("Solana withdrawals require an initialized wallet manager")
	}
	store, err := solanaoutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, err
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("load Solana treasury wallet: %w", err)
	}
	signer, err := solanaoutbound.NewKeySigner(mainWallet.GetPrivateKey())
	if err != nil {
		return nil, err
	}
	// The signer derived its address from the key, the manager from the path.
	// Base58 is case significant and compared exactly downstream, so a
	// divergence here would fail the chain_signer_bindings check at signing
	// time rather than at startup.
	if address := mainWallet.GetAddress().String(); signer.Address() != address {
		return nil, fmt.Errorf(
			"Solana treasury signer holds %s but the wallet manager derived %s",
			signer.Address(), address)
	}
	// Its own client, not the scanner's: a send queued behind a backlog of slot
	// reads is a transaction whose blockhash expires in the queue, and this
	// chain's window is about a minute.
	node, err := solanaoutbound.NewNodeRPC(solana_rpc.New(c.nodeURL()), "")
	if err != nil {
		return nil, err
	}
	owner := c.cfg.Outbound.Owner
	if owner == "" {
		owner = "fiatless-solana-outbound"
	}
	return solanaoutbound.NewWorker(store, node, signer, solanaoutbound.WorkerConfig{
		Owner: owner, NetworkIDs: []uuid.UUID{networkID},
		LeaseDuration: c.cfg.Outbound.LeaseDuration,
		FeeLamports:   c.cfg.Outbound.FeeLamports,
		RetryDelay:    c.cfg.Outbound.RetryDelay,
		ProviderID:    "solana-jsonrpc",
	})
}

// canonicalReference is the CAIP-2 reference for this cluster: the first 32
// characters of its genesis hash. The runtime verifies it against the node
// before provisioning, so a devnet endpoint configured as mainnet is refused
// rather than recorded as an immutable mainnet identity over devnet blocks.
func (c *solanaChain) canonicalReference() string {
	if c.network() == models.SolanaMainnet {
		return solanaruntime.MainnetReference
	}
	return solanaruntime.DevnetReference
}

func (c *solanaChain) Name() string { return "Solana" }

func (c *solanaChain) Config() any { return &c.cfg }

func (c *solanaChain) ApplyProcessMode(mode config.Mode) error {
	return applyProcessMode(&c.cfg.Mode, mode, c.Name())
}

func (c *solanaChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{constants.GetSolanaBlockchainID(c.network())}
}

func (c *solanaChain) Init(d Deps) (bool, error) {
	if err := c.ApplyProcessMode(d.Mode); err != nil {
		return false, err
	}
	if c.cfg.Mnemonic == "" {
		return false, nil
	}
	c.deps = d

	nodeURL := c.nodeURL()
	keyGen := wallet.NewSLIP10Ed25519KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase)
	rpcClient := solana_rpc.New(nodeURL)
	if c.cfg.RPS > 0 {
		rpcClient = solana_rpc.NewWithCustomRPCClient(solana_rpc.NewWithRateLimit(nodeURL, int(math.Ceil(c.cfg.RPS))))
	}
	client := solana_client.NewSolana(rpcClient)

	c.manager = solana.NewWalletManager(keyGen, client, d.Repos, c.network())
	if err := c.manager.Init(); err != nil {
		return false, fmt.Errorf("initialize solana wallet manager: %w", err)
	}
	return true, nil
}

func (c *solanaChain) RegisterRoutes(router *mux.Router) {
	solana_routes.NewHandler(c.manager, c.deps.Repos, c.network()).Register(router)
}

func (c *solanaChain) DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error) {
	networkID := constants.GetSolanaBlockchainID(c.network())
	allocator, err := walletallocation.NewManagerAllocator(
		networkID,
		"solana_base58",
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

func (c *solanaChain) Tasks() []tasks.Task {
	// Canonical mode owns ingestion end to end. The legacy transactions task is
	// deliberately not scheduled alongside it: both write deposits for the same
	// network on a different model, and running them together double-counts.
	// A bundle that exists but has not provisioned contributes no tasks, and the
	// legacy task is NOT resurrected in that case: the operator asked for
	// canonical ingestion, and falling back would write a different model into
	// the same tables.
	if c.bundle != nil {
		out := c.bundle.Tasks()
		if c.withdrawalWorker != nil {
			out = append(out, c.withdrawalWorker.Tasks(c.cfg.Outbound)...)
		}
		return out
	}
	return []tasks.Task{
		c.deps.TaskFactory.CreateSolanaTransactionsTask(constants.GetSolanaBlockchainID(c.network()), 12*time.Hour, 30*time.Second, c.manager, c.deps.Repos),
	}
}

// ValidateTasks proves that canonical mode owns Solana's schedule exactly.
//
// The legacy transactions task is the one that must not appear: it writes
// deposits for the same network on a different model, and running it beside the
// canonical scanner double-counts.
func (c *solanaChain) ValidateTasks(provided []tasks.Task) error {
	if !c.cfg.Canonical.Enabled {
		return nil
	}
	if c.bundle == nil {
		return errors.New("canonical Solana runtime is not provisioned")
	}
	expected := canonicalScannerTasks("solana", c.bundle.NetworkID().String())
	if c.withdrawalWorker != nil {
		expected = append(expected, c.withdrawalWorker.TaskNames(c.cfg.Outbound)...)
	}
	return validateCanonicalTaskCoverage("Solana", provided, expected)
}

func (c *solanaChain) network() models.SolanaNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.SolanaMainnet
	}
	return models.SolanaDevnet
}

// nodeURL returns the configured RPC URL, or the public endpoint for the
// active network when unset — mainnet-beta on mainnet, devnet on testnet.
func (c *solanaChain) nodeURL() string {
	if c.cfg.NodeUrl != "" {
		return c.cfg.NodeUrl
	}
	if c.network() == models.SolanaMainnet {
		return "https://api.mainnet-beta.solana.com"
	}
	return "https://api.devnet.solana.com"
}

// PublicAssetCapabilities reports what THIS process composed for Solana, which
// is the only thing the public API may admit money for.
//
// It reads composed values, never configuration. On mainnet
// SOLANA_OUTBOUND_ENABLED=true refuses the worker outright (A0 containment), so
// mainnet Solana advertises deposit-only and says so truthfully rather than
// queueing payouts no lane can claim.
//
// SPL is ingested but never withdrawable: solanaoutbound's claim query selects
// asset.standard = 'native' alone, so an SPL withdrawal admitted here would sit
// queued forever. Sweeping is absent because no consolidation lane exists.
func (c *solanaChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil {
		return nil
	}
	networkID := constants.GetSolanaBlockchainID(c.network())
	return []repositories.RuntimeAssetCapability{
		{
			NetworkID:         networkID,
			Standard:          models.AssetStandardNative,
			DepositEnabled:    true,
			WithdrawalEnabled: c.withdrawalWorker != nil,
		},
		{
			NetworkID:      networkID,
			Standard:       models.AssetStandardSolanaSPL,
			DepositEnabled: true,
		},
	}
}

var _ PublicAssetCapabilityProvider = (*solanaChain)(nil)

// signerBinding describes the custody identity this deployment signs Solana
// with. Solana derives ed25519 keys, but the PATH is still BIP-44 shaped, which
// is what the scheme records.
func (c *solanaChain) signerBinding() (*provisioning.SignerBinding, error) {
	if c.manager == nil {
		return nil, errors.New("Solana custody binding requires an initialized wallet manager")
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("derive the Solana treasury address: %w", err)
	}
	return &provisioning.SignerBinding{
		Profile:            localSignerProfile,
		DerivationScheme:   "bip44",
		CoinType:           utils.SolanaCoinType,
		MainAddress:        mainWallet.GetAddress().String(),
		MainDerivationPath: c.manager.MainDerivationPath(),
		Mainnet:            c.cfg.Mode == config.ModeMainnet,
		ChangeReason:       "initial Solana custody binding",
	}, nil
}
