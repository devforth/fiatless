package chains

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/status"

	"fiatless/internal/applog"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/scan"
	tronsync "fiatless/internal/chainsync/tron"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/depositrecon"
	depositreaders "fiatless/internal/depositrecon/readers"
	"fiatless/internal/evmsweep"
	historytron "fiatless/internal/historybackfill/tron"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/tokenmeta"
	trontokenmeta "fiatless/internal/tokenmeta/tron"
	"fiatless/internal/treasuryreaders"
	"fiatless/internal/tronoutbound"
	"fiatless/internal/walletallocation"
	"fiatless/internal/wallets/tron"
	tron_grpc "fiatless/pkg/blockchains/tron/client/grpc"
	tronapi "fiatless/pkg/proto/tron/api"
	"fiatless/pkg/services/tronscan"
	"fiatless/pkg/utils"
	"fiatless/pkg/wallet"
)

type tronConfig struct {
	// No env tag: the root config owns MODE.
	Mode       config.Mode
	Mnemonic   string `env:"TRON_WALLET_MNEMONIC"`
	Passphrase string `env:"TRON_WALLET_PASSPHRASE"`
	// No static default: the endpoint depends on MODE (nodeAddress).
	NodeAddress string `env:"TRON_NODE_ADDRESS"`
	// Unset depends on the endpoint (nodeTLS).
	NodeTLS    *bool  `env:"TRON_NODE_TLS, noinit"`
	NodeAPIKey string `env:"TRON_API_KEY"`
	// The gRPC metadata the node provider reads TRON_API_KEY from.
	NodeAPIKeyHeader string  `env:"TRON_API_KEY_HEADER, default=TRON-PRO-API-KEY"`
	RPS              float64 `env:"TRON_RPS, default=10"`
	// The same node's WalletSolidity port; empty derives it (solidityNodeAddress).
	SolidityNodeAddress string `env:"TRON_SOLIDITY_NODE_ADDRESS"`

	// No static default for TronscanBaseURL either: the host depends on MODE (tronscanBaseURL).
	TronscanBaseURL string  `env:"TRONSCAN_BASE_URL"`
	TronscanAPIKey  string  `env:"TRONSCAN_API_KEY"`
	TronscanRPS     float64 `env:"TRONSCAN_RPS, default=5"`

	Canonical tronruntime.Config
	// Text, read by decimalSetting: go-envconfig would read 031 as octal.
	CanonicalConfirmations         string `env:"TRON_CANONICAL_CONFIRMATIONS, default=25"`
	CanonicalConfirmationsApproved string `env:"TRON_CANONICAL_CONFIRMATIONS_APPROVED"`

	Outbound tronoutbound.TaskConfig

	Sweep evmsweep.TronSweepTaskConfig
}

type tronChain struct {
	cfg     tronConfig
	manager *tron.WalletManager
	deps    Deps

	node   *tronsync.NodeRPC
	bundle *tronruntime.Bundle

	// Raw client: the outbound lane needs the broadcast call the ingestion view hides.
	grpcClient       *tron_grpc.TronClient
	withdrawalWorker *tronoutbound.Worker
	sweepWorker      *evmsweep.TronSweepWorker
	custody          *treasuryreaders.Tron
	// The custody reader's solidity node, which the deposit reconciliation reads through too.
	solidity *treasuryreaders.TronSolidity
	tronscan *tronscan.Client

	sweepAssetKeys func() []string
	// Why the sweep lane was left out, named on /readyz; empty when it composed or is off.
	sweepSkipped string

	assetRevision int64

	// Set when the bound treasury is not this seed's: no address, payout or sweep, named on /readyz.
	halt *provisioning.TreasuryHalt

	// Named on /readyz: a node flag left unconfirmed, or on testnet one the node lacks.
	nodeGaps []string
	// Why the history lane was left out, named on /readyz; empty when it is composed.
	historyGap string
}

func (c *tronChain) Name() string { return "Tron" }

// Composition closes a chain it leaves out, so retrying it holds no connection between attempts.
func (c *tronChain) Close() error {
	if c.grpcClient == nil {
		return nil
	}
	err := c.grpcClient.Close()
	if c.solidity != nil {
		err = errors.Join(err, c.solidity.Close())
	}
	return err
}

func (c *tronChain) Config() any { return &c.cfg }

func (c *tronChain) ApplyProcessMode(mode config.Mode) error {
	return applyProcessMode(&c.cfg.Mode, mode, c.Name())
}

func (c *tronChain) BlockchainIDs() []uuid.UUID {
	return []uuid.UUID{constants.GetTronBlockchainID(c.network())}
}

func (c *tronChain) Init(d Deps) (bool, error) {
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

	if err := tronKeyHeaderGate(c.cfg.NodeAPIKeyHeader); err != nil {
		return false, err
	}
	// Before the dial: the client sends the API key on every call, so an insecure channel leaks it at once.
	for _, endpoint := range [][2]string{
		{"TRON_NODE_ADDRESS", c.nodeAddress()}, {"TRON_SOLIDITY_NODE_ADDRESS", c.solidityNodeAddress()},
	} {
		if err := tronTransportGate(c.cfg.Mode, endpoint[0], endpoint[1], c.nodeTLS(), c.cfg.NodeAPIKey); err != nil {
			return false, err
		}
	}
	if err := tronscanTransportGate(c.cfg.Mode, c.tronscanBaseURL()); err != nil {
		return false, err
	}

	grpcClient, err := tron_grpc.NewTronClient(
		c.nodeAddress(), c.cfg.RPS, c.nodeTLS(), c.cfg.NodeAPIKeyHeader, c.cfg.NodeAPIKey)
	if err != nil {
		return false, fmt.Errorf("create tron grpc client: %w", err)
	}
	c.node = tronsync.NewNodeRPC(grpcClient)
	c.grpcClient = grpcClient

	// Initialized in Provision, once the stored binding has been compared.
	c.manager = tron.NewWalletManager(wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase), d.Repos, c.network())
	return true, nil
}

func (c *tronChain) Provision(ctx context.Context) error {
	if c.node == nil {
		return fmt.Errorf("canonical Tron runtime requires an initialized node client")
	}
	required, err := decimalSetting("TRON_CANONICAL_CONFIRMATIONS", c.cfg.CanonicalConfirmations)
	if err != nil {
		return err
	}
	// The shared runtime's own bounds, refused here by name.
	if required < 1 || required > tronMaxConfirmations {
		return fmt.Errorf("TRON_CANONICAL_CONFIRMATIONS is outside 1..%d, the depths the canonical Tron runtime "+
			"accepts: write the block count to require (25 unless set) and recreate the api with the new environment",
			tronMaxConfirmations)
	}
	if err := requireApprovedTronConfirmations(c.cfg.Mode, required, c.cfg.CanonicalConfirmationsApproved); err != nil {
		return err
	}
	config := c.cfg.Canonical
	config.RequiredConfirmations = required
	if config.Owner == "" {
		config.Owner = "fiatless-tron"
	}
	signer, err := c.signerBinding()
	if err != nil {
		return err
	}
	c.halt, err = treasuryHalt(ctx, c.deps.DB, tronruntime.Namespace+":"+c.canonicalReference(),
		constants.GetTronBlockchainID(c.network()), signer, c.seed())
	if err != nil {
		return err
	}
	if c.halt != nil {
		signer = nil
	}
	// Before the first loader composes; compared with the read after the last one (pinAssetRevision).
	revisionBefore, err := newestActivatedAllowlistRevision(
		ctx, c.deps.DB, constants.GetTronBlockchainID(c.network()))
	if err != nil {
		return err
	}
	discovery, historyGap := c.historyDiscovery(ctx)
	c.historyGap = historyGap
	bundle, err := tronruntime.New(c.deps.DB, c.node, tronruntime.Network{
		BlockchainID:     constants.GetTronBlockchainID(c.network()),
		Reference:        c.canonicalReference(),
		Signer:           signer,
		HistoryDiscovery: discovery,
	}, config)
	if err != nil {
		return fmt.Errorf("compose canonical Tron runtime: %w", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		if errors.Is(err, provisioning.ErrSignerBindingMismatch) {
			return fmt.Errorf("provision canonical Tron runtime from TRON_WALLET_MNEMONIC and TRON_WALLET_PASSPHRASE: "+
				"%w; recreate the api with the seed and passphrase that derive the stored one; see "+
				"docs/runbooks/mainnet-launch-checklist.md section 4", err)
		}
		if errors.Is(err, tronruntime.ErrNetworkMismatch) {
			return fmt.Errorf("the node at TRON_NODE_ADDRESS is on another network: %w; point TRON_NODE_ADDRESS at "+
				"a Tron %s node and recreate the api with the new environment", err, strings.ToLower(string(c.network())))
		}
		// Every gRPC error here is that node's, its genesis read first.
		if _, fromNode := status.FromError(err); fromNode {
			return fmt.Errorf("the node at TRON_NODE_ADDRESS (TLS per TRON_NODE_TLS) could not be read: %w; check that "+
				"TRON_NODE_ADDRESS reaches a Tron %s node and that TRON_NODE_TLS, now %t, matches whether it speaks TLS, "+
				"then recreate the api with the new environment", withoutUserInfo(err, c.nodeAddress()),
				strings.ToLower(string(c.network())), c.nodeTLS())
		}
		return fmt.Errorf("provision canonical Tron runtime: %w", err)
	}
	// After the binding: a seed that derives another treasury must not leave a second custody root behind.
	if c.halt == nil {
		if err := c.manager.Init(); err != nil {
			return fmt.Errorf("initialize tron wallet manager: %w", c.seed().custodyRoot(err))
		}
	}
	// Mainnet only, as on EVM: testnet changes a depth through the console's door.
	if c.network() == models.TronMainnet {
		if err := warnUnappliedDepth(ctx, c.deps.DB, bundle.NetworkID(), tronruntime.Namespace+":"+c.canonicalReference(),
			"TRON_CANONICAL_CONFIRMATIONS", required, "Set TRON_CANONICAL_CONFIRMATIONS and "+
				"TRON_CANONICAL_CONFIRMATIONS_APPROVED back to the stored count, or rotate the policy head in a "+
				"reviewed change as docs/runbooks/mainnet-launch-checklist.md, section 3 describes"); err != nil {
			return err
		}
	}
	if err := c.checkNodeFlags(ctx); err != nil {
		return err
	}

	worker, err := c.buildWithdrawalWorker(bundle.NetworkID())
	if err != nil {
		return fmt.Errorf("compose canonical Tron withdrawal worker: %w", err)
	}
	sweeper, err := c.buildSweepWorker(bundle)
	if err != nil {
		return fmt.Errorf("compose canonical Tron sweep worker: %w", err)
	}
	solidity, err := treasuryreaders.DialTronSolidity(c.solidityNodeAddress(), c.cfg.RPS, c.nodeTLS(),
		c.cfg.NodeAPIKeyHeader, c.cfg.NodeAPIKey, c.grpcClient.GetRawClient())
	if err != nil {
		return fmt.Errorf("compose the Tron treasury custody reader: %w", err)
	}
	custody, err := treasuryreaders.NewTron(c.deps.DB, bundle.NetworkID(), solidity)
	if err != nil {
		return fmt.Errorf("compose the Tron treasury custody reader: %w", err)
	}
	c.bundle = bundle
	c.withdrawalWorker = worker
	c.sweepWorker = sweeper
	c.custody, c.solidity = custody, solidity

	revisionAfter, err := newestActivatedAllowlistRevision(ctx, c.deps.DB, bundle.NetworkID())
	if err != nil {
		return err
	}
	pinned, err := pinAssetRevision("Tron", revisionBefore, revisionAfter)
	if err != nil {
		return err
	}
	c.assetRevision = pinned
	return nil
}

// No mainnet refusal: unswept balances are a cost decision, not stuck customer money.
func (c *tronChain) buildSweepWorker(
	bundle *tronruntime.Bundle,
) (*evmsweep.TronSweepWorker, error) {
	networkID := bundle.NetworkID()
	reference := c.canonicalReference()
	// Decide without the database first: a chain whose Init never ran has none.
	if !c.cfg.Sweep.Enabled || c.halt != nil {
		return nil, nil
	}
	if c.grpcClient == nil {
		return nil, errors.New("Tron sweeping requires an initialized node client")
	}
	if _, err := resolveTronSweepPolicies(c.cfg.Sweep); err != nil {
		return nil, fmt.Errorf("resolve Tron sweep configuration: %w", err)
	}
	if err := refuseUnpolicedSweepAssets(c.deps.DB, networkID, "Tron"); err != nil {
		return nil, err
	}
	// The bundle parameter, not c.bundle: Provision assigns that only after this returns. On when unset, the lane is
	// left out and named on /readyz rather than taking the chain's deposits down with it.
	if err := tronSweepHistoryGate(bundle.ActivationHook(), c.historyGap); err != nil {
		c.sweepSkipped = err.Error()
		applog.L().Error("Tron sweep lane skipped", "reason", c.sweepSkipped)
		return nil, nil
	}
	policies, err := tronSweepPolicyChain.livePolicies(context.Background(), c.deps.DB,
		[]evmsweep.PolicyNetwork{tronSweepPolicyChain.network(networkID, 0, reference)})
	if err != nil {
		return nil, err
	}
	c.sweepAssetKeys = func() []string { return policies.AssetKeys(networkID) }
	config := c.cfg.Sweep

	node, err := evmsweep.NewTronSweepNode(c.grpcClient)
	if err != nil {
		return nil, err
	}
	observation, err := evmsweep.NewTronObservationNetwork(
		networkID, reference, tronSweepProviderID, node,
	)
	if err != nil {
		return nil, err
	}
	planning, err := evmsweep.NewTronPlanningNetwork(
		networkID, reference, tronSweepProviderID, node,
		evmsweep.TronFeePolicyDigest(),
	)
	if err != nil {
		return nil, err
	}
	planning = planning.WithFeeLimit(c.cfg.Outbound.FeeLimitSun)

	store, err := evmsweep.NewStore(c.deps.DB, policies)
	if err != nil {
		return nil, err
	}
	resolver, err := NewTronSweepSourceSignerResolver(
		networkID, wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase),
	)
	if err != nil {
		return nil, err
	}
	executions, err := evmsweep.NewTronExecutionStore(c.deps.DB, policies, resolver)
	if err != nil {
		return nil, err
	}
	// Separate broadcaster: TronSweepNode cannot broadcast, so no observation or fee path can move money.
	return evmsweep.NewTronSweepWorker(
		store, executions, observation, planning,
		tronoutbound.NewNodeRPC(c.grpcClient), config.WorkerConfig(),
	)
}

func (c *tronChain) buildWithdrawalWorker(networkID uuid.UUID) (*tronoutbound.Worker, error) {
	if !c.cfg.Outbound.Enabled || c.halt != nil {
		return nil, nil
	}
	if c.grpcClient == nil {
		return nil, errors.New("Tron withdrawals require an initialized node client")
	}
	store, err := tronoutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, err
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("load Tron treasury wallet: %w", err)
	}
	signer, err := tronoutbound.NewKeySigner(mainWallet.GetPrivateKey())
	if err != nil {
		return nil, err
	}
	treasury, err := evmsweep.NewTronSweepNode(c.grpcClient)
	if err != nil {
		return nil, err
	}
	config := c.cfg.Outbound.WorkerConfig(networkID)
	// Owner, round 31: an expired payout is signed again only once Tronscan also shows its send absent.
	if config.Absence, err = tronoutbound.NewTronscanWitness(c.tronscanClient(), c.canonicalReference()); err != nil {
		return nil, err
	}
	return tronoutbound.NewWorker(
		store, tronOutboundNode{tronoutbound.NewNodeRPC(c.grpcClient), treasury}, signer, config)
}

// One client, so a payout's lookups and the history reads share one rate limiter and the payout's go first.
func (c *tronChain) tronscanClient() *tronscan.Client {
	if c.tronscan == nil {
		c.tronscan = tronscan.NewClient(c.tronscanBaseURL(), c.cfg.TronscanAPIKey, c.cfg.TronscanRPS, nil)
	}
	return c.tronscan
}

// Sends through the outbound node, reads the treasury through the sweep lane's read-only one.
type tronOutboundNode struct {
	*tronoutbound.NodeRPC
	*evmsweep.TronSweepNode
}

func (c *tronChain) ValidateTasks(provided []tasks.Task) error {
	if c.bundle == nil || !c.bundle.Ready() {
		return errors.New("canonical Tron runtime is not provisioned")
	}
	expected := append(canonicalScannerTasks("tron", c.bundle.NetworkID().String()),
		treasuryreaders.TronTaskName(c.bundle.NetworkID()), depositrecon.TaskName(c.bundle.NetworkID()))
	if history := c.bundle.HistoryTask(); history != nil {
		expected = append(expected, history.Name)
	}
	// Both lanes name their own loops; restating them here is how one goes missing.
	if c.withdrawalWorker != nil {
		expected = append(expected, c.withdrawalWorker.TaskNames(c.cfg.Outbound)...)
	}
	if c.sweepWorker != nil {
		expected = append(expected, c.sweepWorker.TaskNames(c.cfg.Sweep)...)
	}
	return validateCanonicalTaskCoverage("Tron", provided, expected)
}

// Written to an immutable runtime-identity row: a wrong value cannot be corrected in place.
func (c *tronChain) canonicalReference() string {
	if c.network() == models.TronMainnet {
		return tronruntime.MainnetReference
	}
	return tronruntime.NileReference
}

func (c *tronChain) DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error) {
	networkID := constants.GetTronBlockchainID(c.network())
	allocator, err := walletallocation.NewManagerAllocator(
		networkID,
		"tron_base58check",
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

func (c *tronChain) network() models.TronNetwork {
	if c.cfg.Mode == config.ModeMainnet {
		return models.TronMainnet
	}
	return models.TronTestnetNile
}

// TronGrid mainnet serves TLS only on 443; Nile's 443 certificate does not name its host, so Nile stays plaintext.
func (c *tronChain) nodeAddress() string {
	if c.cfg.NodeAddress != "" {
		return c.cfg.NodeAddress
	}
	if c.network() == models.TronMainnet {
		return "grpc.trongrid.io:443"
	}
	return "grpc.nile.trongrid.io:50051"
}

// Unset: TLS where mainnet refuses plaintext, a public host; plaintext elsewhere, as before.
func (c *tronChain) nodeTLS() bool {
	if c.cfg.NodeTLS != nil {
		return *c.cfg.NodeTLS
	}
	return c.cfg.Mode == config.ModeMainnet && publicEndpoint(c.nodeAddress())
}

// Under TLS the node's own address: a TLS front, TronGrid's 443 included, serves WalletSolidity beside Wallet.
// In plaintext java-tron serves it on 50061, TronGrid's mainnet host on 50052.
func (c *tronChain) solidityNodeAddress() string {
	if c.cfg.SolidityNodeAddress != "" {
		return c.cfg.SolidityNodeAddress
	}
	if c.nodeTLS() {
		return c.nodeAddress()
	}
	host, _, err := net.SplitHostPort(c.nodeAddress())
	if err != nil {
		host = c.nodeAddress()
	}
	if strings.EqualFold(host, "grpc.trongrid.io") {
		return net.JoinHostPort(host, "50052")
	}
	return net.JoinHostPort(host, "50061")
}

func (c *tronChain) tronscanBaseURL() string {
	if c.cfg.TronscanBaseURL != "" {
		return c.cfg.TronscanBaseURL
	}
	if c.network() == models.TronMainnet {
		return "https://apilist.tronscanapi.com"
	}
	return "https://nileapi.tronscan.org"
}

func (c *tronChain) Tasks() []tasks.Task {
	// Nil until Provision succeeds, so a mis-sequenced startup schedules nothing rather than half its ingestion.
	if c.bundle == nil {
		return nil
	}
	out := c.bundle.Tasks()
	if c.custody != nil {
		out = append(out, c.custody.Task(),
			depositrecon.Task(c.deps.DB, c.bundle.NetworkID(), depositreaders.Tron(c.solidity)))
	}
	if c.withdrawalWorker != nil {
		out = append(out, c.withdrawalWorker.Tasks(c.cfg.Outbound)...)
	}
	if history := c.bundle.HistoryTask(); history != nil {
		out = append(out, *history)
	}
	if c.sweepWorker != nil {
		out = append(out, c.sweepWorker.Tasks(c.cfg.Sweep)...)
	}
	return out
}

// From the manager the outbound lane signs with: chain_signer_bindings is immutable, so a mismatch is permanent.
func (c *tronChain) signerBinding() (*provisioning.SignerBinding, error) {
	if c.manager == nil {
		return nil, errors.New("Tron custody binding requires an initialized wallet manager")
	}
	mainWallet, err := c.manager.GetMainWallet()
	if err != nil {
		return nil, fmt.Errorf("derive the Tron treasury address: %w", err)
	}
	return &provisioning.SignerBinding{
		Profile:            localSignerProfile,
		DerivationScheme:   "bip44",
		CoinType:           utils.TronCoinType,
		MainAddress:        mainWallet.GetAddress().String(),
		MainDerivationPath: c.manager.MainDerivationPath(),
		ChangeReason:       "initial Tron custody binding",
	}, nil
}

// The gap says why history was left out.
func (c *tronChain) historyDiscovery(ctx context.Context) (historytron.Discovery, string) {
	base := c.tronscanBaseURL()
	if strings.TrimSpace(base) == "" {
		return nil, ""
	}
	client := c.tronscanClient()
	var host string
	if parsed, err := url.Parse(strings.TrimSpace(base)); err == nil {
		host = parsed.Hostname()
	}
	// The defaults serve their mode's network; a URL set by hand may not.
	if c.cfg.TronscanBaseURL != "" {
		if gap := c.tronscanNetworkGap(ctx, client, host); gap != "" {
			applog.L().Error("tron history left out", "reason", gap)
			return nil, gap
		}
	}
	discovery, err := historytron.NewTronscanDiscovery(client, fmt.Sprintf(
		"the Tronscan request to TRONSCAN_BASE_URL (host %q) failed; check that setting and TRONSCAN_API_KEY", host))
	if err != nil {
		applog.L().Warn("tron history discovery disabled", "err", err)
		return nil, ""
	}
	return discovery, ""
}

const tronscanProbeTimeout = 10 * time.Second

// Only proof refuses: a Tronscan whose genesis is another network's would complete walks against the wrong chain.
// Any other answer is the history jobs' to wait out, by name.
func (c *tronChain) tronscanNetworkGap(ctx context.Context, client *tronscan.Client, host string) string {
	ctx, cancel := context.WithTimeout(ctx, tronscanProbeTimeout)
	defer cancel()
	genesis, listed, err := client.BlockByNumber(ctx, 0)
	hash := strings.ToLower(genesis.Hash)
	if err != nil || !listed || len(hash) != 64 || strings.Trim(hash, "0123456789abcdef") != "" {
		answer := "no genesis block"
		var status *tronscan.StatusError
		if errors.As(err, &status) {
			answer = fmt.Sprintf("HTTP %d", status.Code)
		} else if err != nil {
			answer = "no answer"
		}
		applog.L().Warn("Tronscan at TRONSCAN_BASE_URL did not confirm its network at startup; Tron history "+
			"jobs wait on it by name", "host", host, "answer", answer)
		return ""
	}
	want := strings.TrimPrefix(c.canonicalReference(), "0x")
	if strings.HasSuffix(hash, want) {
		return ""
	}
	return fmt.Sprintf("Tron wallet history is not composed: Tronscan at TRONSCAN_BASE_URL serves another network "+
		"(its genesis block ends %s, this %s network's ends %s), so no Tron deposit wallet's history completes and "+
		"none is swept; set TRONSCAN_BASE_URL to this network's Tronscan API and recreate the api with the new "+
		"environment",
		hash[56:], strings.ToLower(string(c.network())), want)
}

func (c *tronChain) ActivationHook() walletallocation.ActivationHook {
	if c.bundle == nil {
		return nil
	}
	return c.bundle.ActivationHook()
}

func (c *tronChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	// Zero means the pin was refused (a split process): advertise nothing.
	if c.bundle == nil || c.assetRevision == 0 {
		return nil
	}
	networkID := constants.GetTronBlockchainID(c.network())
	capabilities := make([]repositories.RuntimeAssetCapability, 0, 2)
	for _, standard := range []models.AssetStandard{
		models.AssetStandardNative,
		models.AssetStandardTronTRC20,
	} {
		capabilities = append(capabilities, repositories.RuntimeAssetCapability{
			NetworkID:         networkID,
			Standard:          standard,
			AllowlistRevision: c.assetRevision,
			// The scanner adopts admissions in-process; without this every asset goes dark until a restart.
			LiveRevision:      c.bundle.Revision,
			DepositEnabled:    c.halt == nil,
			WithdrawalEnabled: c.withdrawalWorker != nil,
			SweepEnabled:      c.sweepWorker != nil,
			SweepAssetKeys:    c.sweepAssetKeys,
		})
	}
	return capabilities
}

func (c *tronChain) TreasuryHalts() []provisioning.TreasuryHalt { return haltList(c.halt) }

func (c *tronChain) LiveRevisions() map[uuid.UUID]func() int64 {
	if c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]func() int64{c.bundle.NetworkID(): c.bundle.Revision}
}

func (c *tronChain) SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener {
	if c.sweepWorker == nil || c.bundle == nil {
		return nil
	}
	return map[uuid.UUID]SweepSessionOpener{c.bundle.NetworkID(): c.sweepWorker}
}

func (c *tronChain) TokenDescribers() map[uuid.UUID]tokenmeta.Describer {
	if c.grpcClient == nil {
		return nil
	}
	return map[uuid.UUID]tokenmeta.Describer{
		constants.GetTronBlockchainID(c.network()): trontokenmeta.NewTRC20Describer(c.grpcClient.GetRawClient()),
	}
}

// Only vm.supportConstant is readable (GetNodeInfo); vm.saveInternalTx is not, so the runbook states it.
func (c *tronChain) checkNodeFlags(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, scan.ProvisionReadTimeout)
	defer cancel()
	c.nodeGaps = nil
	info, err := c.grpcClient.GetNodeInfo(ctx, &tronapi.EmptyMessage{})
	if err != nil {
		// Unconfirmed is named, not refused: a restart still composes on a node silent at its last read.
		applog.L().Warn("the Tron node did not answer GetNodeInfo", "error", err)
		c.nodeGaps = []string{"the Tron node at TRON_NODE_ADDRESS did not answer GetNodeInfo at startup, so its " +
			"vm.supportConstant is unconfirmed; point TRON_NODE_ADDRESS at a java-tron node that answers it"}
		return nil
	}
	if info.GetConfigNodeInfo().GetSupportConstant() {
		return nil
	}
	missing := "the Tron node at TRON_NODE_ADDRESS runs with vm.supportConstant = false, so it answers no " +
		"constant call and payout and sweep fee estimates and token reads fail; set it to true and restart the node"
	if c.cfg.Mode == config.ModeMainnet {
		return errors.New(missing)
	}
	c.nodeGaps = []string{missing}
	return nil
}

func (c *tronChain) SkippedSweeps() []string {
	if c.sweepSkipped == "" {
		return nil
	}
	return []string{"network tron:" + c.canonicalReference() + ": " + c.sweepSkipped}
}

func (c *tronChain) CoverageGaps() []string {
	if c.historyGap == "" {
		return c.nodeGaps
	}
	return append(slices.Clone(c.nodeGaps), c.historyGap)
}

func (c *tronChain) openTokenReader(ctx context.Context, _ uuid.UUID) (tokenmeta.Describer, func(), error) {
	if err := tronKeyHeaderGate(c.cfg.NodeAPIKeyHeader); err != nil {
		return nil, nil, err
	}
	if err := tronTransportGate(c.cfg.Mode, "TRON_NODE_ADDRESS", c.nodeAddress(), c.nodeTLS(), c.cfg.NodeAPIKey); err != nil {
		return nil, nil, err
	}
	client, err := tron_grpc.NewTronClient(
		c.nodeAddress(), c.cfg.RPS, c.nodeTLS(), c.cfg.NodeAPIKeyHeader, c.cfg.NodeAPIKey)
	if err != nil {
		return nil, nil, fmt.Errorf("create tron grpc client: %w", err)
	}
	if err := tronruntime.VerifyGenesis(ctx, tronsync.NewNodeRPC(client), c.canonicalReference()); err != nil {
		_ = client.Close()
		return nil, nil, fmt.Errorf("verify the Tron node at TRON_NODE_ADDRESS: %w", err)
	}
	return tronCLIReader{trontokenmeta.NewTRC20Describer(client.GetRawClient()), client.GetRawClient()},
		func() { _ = client.Close() }, nil
}

// The CLI's reader of the configured node: a token's contract, and a transaction as the node records it, for
// tron-unreadable-check. Only the outer message is decoded: a contract's own bytes stay unread.
type tronCLIReader struct {
	*trontokenmeta.TRC20Describer
	wallet tronapi.WalletClient
}

func (r tronCLIReader) TronTransaction(ctx context.Context, txID string) (string, int64, error) {
	id, err := hex.DecodeString(txID)
	if err != nil || len(id) != 32 {
		return "", 0, fmt.Errorf("transaction id %q is not 32 bytes of hex", txID)
	}
	transaction, err := r.wallet.GetTransactionById(ctx, &tronapi.BytesMessage{Value: id})
	if err != nil {
		return "", 0, fmt.Errorf("GetTransactionById: %w", err)
	}
	contracts := transaction.GetRawData().GetContract()
	if len(contracts) == 0 {
		return "", 0, errors.New("GetTransactionById gave no transaction with a contract")
	}
	info, err := r.wallet.GetTransactionInfoById(ctx, &tronapi.BytesMessage{Value: id})
	if err != nil {
		return "", 0, fmt.Errorf("GetTransactionInfoById: %w", err)
	}
	if !bytes.Equal(info.GetId(), id) {
		return "", 0, errors.New("GetTransactionInfoById gave no record of the transaction executing in a block")
	}
	return contracts[0].GetType().String(), info.GetBlockNumber(), nil
}

var (
	_ ActivationHookProvider        = (*tronChain)(nil)
	_ PublicAssetCapabilityProvider = (*tronChain)(nil)
	_ SweepSessionOpenerProvider    = (*tronChain)(nil)
	_ SweepSkipReporter             = (*tronChain)(nil)
	_ TokenDescriberProvider        = (*tronChain)(nil)
	_ tokenReaderOpener             = (*tronChain)(nil)
	_ CoverageGapReporter           = (*tronChain)(nil)
	_ TreasuryHaltReporter          = (*tronChain)(nil)
)

// Tron's solidification depth: shallower blocks can still be forked away. A floor, not a default.
const tronSolidifiedConfirmations = 19

// chainsync/runtime's ceiling for a confirmation count.
const tronMaxConfirmations = 10_000

// Testnet never reads the approval.
func requireApprovedTronConfirmations(mode config.Mode, required int64, approval string) error {
	if mode != config.ModeMainnet {
		return nil
	}
	if approval == "" {
		return fmt.Errorf(
			"mainnet TRON_CANONICAL_CONFIRMATIONS requires an explicit "+
				"TRON_CANONICAL_CONFIRMATIONS_APPROVED=%d restating "+
				"TRON_CANONICAL_CONFIRMATIONS; refusing to seed an immutable "+
				"confirmation policy no operator approved", required)
	}
	approved, err := decimalSetting("TRON_CANONICAL_CONFIRMATIONS_APPROVED", approval)
	if err != nil {
		return err
	}
	if approved != required {
		return fmt.Errorf(
			"TRON_CANONICAL_CONFIRMATIONS_APPROVED does not match "+
				"TRON_CANONICAL_CONFIRMATIONS=%d: the approval must restate the "+
				"depth actually seeded, and the policy revision is immutable once "+
				"written: restate it and recreate the api with the new environment", required)
	}
	if required < tronSolidifiedConfirmations {
		return fmt.Errorf(
			"TRON_CANONICAL_CONFIRMATIONS=%d is below Tron's solidification depth "+
				"of %d: a block that shallow can still be forked away by consensus, "+
				"so mainnet may not treat it as confirmed",
			required, tronSolidifiedConfirmations)
	}
	return nil
}

// Names the setting, never its value: an address pasted wrong may be a key.
func tronTransportGate(mode config.Mode, setting, address string, useTLS bool, apiKey string) error {
	if strings.TrimSpace(apiKey) != "" && !useTLS {
		return errors.New(
			"TRON_API_KEY is set with TRON_NODE_TLS=false: the key is sent in the " +
				"TRON_API_KEY_HEADER metadata on every call and an insecure gRPC channel " +
				"puts it on the wire in cleartext. Set TRON_NODE_TLS=true, or clear " +
				"TRON_API_KEY if the node needs no credential, and recreate the api with the new environment")
	}
	if mode != config.ModeMainnet || useTLS || !publicEndpoint(address) {
		return nil
	}
	return fmt.Errorf(
		"mainnet %s names a public host, so it requires TRON_NODE_TLS=true: signed transactions would otherwise be "+
			"broadcast over plaintext gRPC to a public host; set TRON_NODE_TLS=true, or point %s at a loopback or "+
			"private address, and recreate the api with the new environment", setting, setting)
}

// gRPC refuses other characters on every call and drops its reserved names silently. Never echoed: it may be a key.
func tronKeyHeaderGate(header string) error {
	name := strings.ToLower(header)
	valid := name == "" || (strings.Trim(name, "0123456789abcdefghijklmnopqrstuvwxyz-_.") == "" &&
		!strings.HasPrefix(name, "grpc-") && !strings.HasSuffix(name, "-bin") &&
		name != "content-type" && name != "user-agent" && name != "te")
	if valid {
		return nil
	}
	return errors.New("TRON_API_KEY_HEADER is not a header name a gRPC call can carry: use only letters, digits, " +
		"'-', '_' and '.', and no grpc- prefix, -bin suffix, content-type, user-agent or te; set the header your Tron " +
		"node provider reads its key from (TRON-PRO-API-KEY for TronGrid, the default) and recreate the api with the " +
		"new environment")
}

// The node rule: Tronscan receives TRONSCAN_API_KEY with every request. Names the setting, never the URL.
func tronscanTransportGate(mode config.Mode, raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if mode != config.ModeMainnet || (err == nil && parsed.Host != "" &&
		(parsed.Scheme == "https" || parsed.Scheme == "http")) {
		return nodeTransportGate(mode, "TRONSCAN_BASE_URL", raw, false)
	}
	return errors.New("mainnet TRONSCAN_BASE_URL must be an https:// URL: plain http is allowed only to a literal " +
		"loopback or private address, since over a public network it would carry TRONSCAN_API_KEY in the clear and " +
		"let any hop hide a wallet's history; set Tronscan's https:// URL and recreate the api with the new environment")
}

// A gRPC error quotes its target, user info included; an address without any keeps the error chain.
func withoutUserInfo(err error, address string) error {
	at := strings.LastIndex(address, "@")
	if at < 0 {
		return err
	}
	if userInfo := address[strings.LastIndex(address[:at], "/")+1 : at]; userInfo != "" {
		return errors.New(strings.ReplaceAll(err.Error(), userInfo, "<user info>"))
	}
	return err
}

// net/http quotes a value that is no URL in its error, and a key may be pasted here by mistake: refused by name.
// Then mainnet's transport rule.
func nodeURLGate(mode config.Mode, setting, raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err == nil && parsed.Host != "" && (parsed.Scheme == "https" || parsed.Scheme == "http") {
		return nodeTransportGate(mode, setting, raw, false)
	}
	return fmt.Errorf("%s is not an http:// or https:// URL with a host: set the node's URL and recreate the api with "+
		"the new environment", setting)
}

// Literal classification: DNS never decides, so a wrong guess only ever asks for TLS.
func publicEndpoint(address string) bool {
	host := strings.TrimSpace(address)
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return true
	}
	// The name alone: a resolver may send any other name, node.localhost included, off the host.
	if strings.EqualFold(host, "localhost") {
		return false
	}
	parsed, err := netip.ParseAddr(host)
	if err != nil {
		return true
	}
	parsed = parsed.Unmap()
	return !parsed.IsLoopback() && !parsed.IsPrivate() &&
		!parsed.IsLinkLocalUnicast() && !parsed.IsUnspecified()
}

func tronSweepHistoryGate(hook walletallocation.ActivationHook, historyGap string) error {
	if hook == nil && historyGap != "" {
		return errors.New("TRON_SWEEP_ENABLED=true but " + historyGap)
	}
	if hook == nil {
		return errors.New(
			"TRON_SWEEP_ENABLED=true but no Tron history lane is composed: the sweep lane " +
				"selects only deposit wallets at history_sync_status='completed', and only the " +
				"history backfill advances that. Configure TRONSCAN_BASE_URL so wallet history " +
				"can be imported")
	}
	return nil
}
