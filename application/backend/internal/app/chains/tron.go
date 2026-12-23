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
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/credits"
	tron_grpc "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/grpc"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/jsonrpc"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	tronsync "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	depositreaders "github.com/devforth/fiatless/application/backend/internal/depositrecon/readers"
	historytron "github.com/devforth/fiatless/application/backend/internal/historybackfill/tron"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	tronapi "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/services/tronscan"
	"github.com/devforth/fiatless/application/backend/internal/sweeps"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
	trontokenmeta "github.com/devforth/fiatless/application/backend/internal/tokenmeta/tron"
	"github.com/devforth/fiatless/application/backend/internal/treasuryreaders"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
	"github.com/devforth/fiatless/application/backend/internal/wallets/tron"
	"gorm.io/gorm"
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
	// The node's JSON-RPC URL, which cheap reads take token transfers from; empty derives TronGrid's (nodeHTTPURL).
	NodeHTTPURL string `env:"TRON_NODE_HTTP_URL"`

	// No static default for TronscanBaseURL either: the host depends on MODE (tronscanBaseURL).
	TronscanBaseURL string  `env:"TRONSCAN_BASE_URL"`
	TronscanAPIKey  string  `env:"TRONSCAN_API_KEY"`
	TronscanRPS     float64 `env:"TRONSCAN_RPS, default=5"`

	Canonical tronruntime.Config
	// Seeds only a new network's confirmation policy, in both modes; the stored count governs after it.
	// Text, read by decimalSetting: go-envconfig would read 031 as octal.
	CanonicalConfirmations string `env:"TRON_CANONICAL_CONFIRMATIONS, default=25"`

	Outbound tronoutbound.TaskConfig

	Sweep tronSweepConfig
}

type tronChain struct {
	cfg     tronConfig
	manager *tron.WalletManager
	deps    Deps

	node   *tronsync.NodeRPC
	bundle *tronruntime.Bundle

	// Every client of the node's account shares it: the plan's limits are the account's.
	pacer *credits.Pacer
	// The storedReadMode last written or read, so a refusal repeated on every call writes the mode once.
	recorded atomic.Value
	// Nil when no JSON-RPC address is known (nodeHTTPURL).
	logs *jsonrpc.Client

	// Raw client: the outbound lane needs the broadcast call the ingestion view hides.
	grpcClient       *tron_grpc.TronClient
	withdrawalWorker *tronoutbound.Worker
	sweepWorker      *tronoutbound.SweepWorker
	sweepPlanner     *sweeps.Planner
	custody          *treasuryreaders.Tron
	// The custody reader's solidity node, which the deposit reconciliation reads through too.
	solidity *treasuryreaders.TronSolidity
	tronscan *tronscan.Client

	sweepAssetKeys func() []string
	// Why the sweep lane was left out, named on /readyz; empty when it composed or is off.
	sweepSkipped string

	// Set when the bound treasury is not this seed's: no address, payout or sweep, named on /readyz.
	halt *provisioning.TreasuryHalt

	// Named on /readyz: a node flag left unconfirmed.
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
	return []uuid.UUID{chainids.GetTronBlockchainID(c.network())}
}

func (c *tronChain) Init(d Deps) (bool, error) {
	if err := c.ApplyProcessMode(d.Mode); err != nil {
		return false, err
	}
	if c.cfg.Mnemonic == "" {
		return false, nil
	}
	if err := c.seed().refusal(); err != nil {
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

	c.pacer = credits.NewPacer()
	c.pacer.OnRefusal(c.refused)
	logs, err := c.composeLogs()
	if err != nil {
		return false, err
	}
	grpcClient, err := tron_grpc.NewTronClient(c.nodeAddress(), c.cfg.RPS, c.nodeTLS(), c.cfg.NodeAPIKeyHeader,
		c.cfg.NodeAPIKey, c.pacer.UnaryClientInterceptor())
	if err != nil {
		return false, fmt.Errorf("create tron grpc client: %w", err)
	}
	c.node = tronsync.NewNodeRPC(grpcClient)
	c.grpcClient, c.logs = grpcClient, logs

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
		chainids.GetTronBlockchainID(c.network()), signer, c.seed())
	if err != nil {
		return err
	}
	if c.halt != nil {
		signer = nil
	}
	discovery, historyGap := c.historyDiscovery(ctx)
	c.historyGap = historyGap
	freshness, err := historytron.NewFreshness(c.grpcClient, c.node)
	if err != nil {
		return err
	}
	cheap := &tronsync.CheapReads{Ranges: c.node, LogsSetting: tronHTTPSetting,
		Cheap: func() bool { cheap, _ := c.pacer.Plan(); return cheap }}
	if c.logs != nil {
		cheap.Logs = c.logs
	}
	bundle, err := tronruntime.New(c.deps.DB, c.node, tronruntime.Network{
		BlockchainID:     chainids.GetTronBlockchainID(c.network()),
		Reference:        c.canonicalReference(),
		Signer:           signer,
		HistoryDiscovery: discovery,
		Freshness:        freshness,
		Cheap:            cheap,
	}, config)
	if err != nil {
		return fmt.Errorf("compose canonical Tron runtime: %w", err)
	}
	if err := bundle.Provision(ctx); err != nil {
		if errors.Is(err, provisioning.ErrSignerBindingMismatch) {
			return fmt.Errorf("provision canonical Tron runtime from TRON_WALLET_MNEMONIC and TRON_WALLET_PASSPHRASE: "+
				"%w; recreate the api with the seed and passphrase that derive the stored one; see "+
				"https://fiatless.devforth.io/operate/install/launch-checklist#bind-treasuries", err)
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
	if err := c.checkNodeFlags(ctx); err != nil {
		return err
	}
	if err := c.settlePlan(ctx); err != nil {
		return err
	}

	worker, err := c.buildWithdrawalWorker(bundle.NetworkID())
	if err != nil {
		return fmt.Errorf("compose canonical Tron withdrawal worker: %w", err)
	}
	sweeper, planner, err := c.buildSweepLane(bundle)
	if err != nil {
		return fmt.Errorf("compose canonical Tron sweep lane: %w", err)
	}
	solidity, err := treasuryreaders.DialTronSolidity(c.solidityNodeAddress(), c.cfg.RPS, c.nodeTLS(),
		c.cfg.NodeAPIKeyHeader, c.cfg.NodeAPIKey, c.grpcClient.GetRawClient(), c.pacer.UnaryClientInterceptor())
	if err != nil {
		return fmt.Errorf("compose the Tron treasury custody reader: %w", err)
	}
	custody, err := treasuryreaders.NewTron(c.deps.DB, bundle.NetworkID(), solidity)
	if err != nil {
		return fmt.Errorf("compose the Tron treasury custody reader: %w", err)
	}
	c.bundle = bundle
	c.withdrawalWorker = worker
	c.sweepWorker, c.sweepPlanner = sweeper, planner
	c.custody, c.solidity = custody, solidity
	return nil
}

// No mainnet refusal: unswept balances are a cost decision, not stuck customer money.
func (c *tronChain) buildSweepLane(bundle *tronruntime.Bundle) (*tronoutbound.SweepWorker, *sweeps.Planner, error) {
	networkID := bundle.NetworkID()
	reference := c.canonicalReference()
	// Decide without the database first: a chain whose Init never ran has none.
	if c.halt != nil {
		return nil, nil, nil
	}
	if c.grpcClient == nil {
		return nil, nil, errors.New("Tron sweeping requires an initialized node client")
	}
	// The bundle parameter, not c.bundle: Provision assigns that only after this returns. The lane is left out and
	// named on /readyz and the network page rather than taking the chain's deposits down with it.
	if err := tronSweepHistoryGate(bundle.HasHistory()); err != nil {
		c.sweepSkipped = err.Error()
		applog.L().Error("Tron sweep lane skipped", "reason", c.sweepSkipped)
		return nil, nil, nil
	}
	policies, err := tronSweepPolicyChain.livePolicies(context.Background(), c.deps.DB,
		[]sweeps.PolicyNetwork{tronSweepPolicyChain.network(networkID, 0, reference)})
	if err != nil {
		return nil, nil, err
	}
	c.sweepAssetKeys = func() []string { return policies.AssetKeys(networkID) }
	store, err := tronoutbound.NewStore(c.deps.DB)
	if err != nil {
		return nil, nil, err
	}
	read, err := tronoutbound.NewReadNode(c.grpcClient)
	if err != nil {
		return nil, nil, err
	}
	keys, err := tronoutbound.NewDepositKeys(wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase))
	if err != nil {
		return nil, nil, err
	}
	config := c.cfg.Outbound.SweepWorkerConfig(networkID)
	// A sweep signs for a payout's lifetime and is proven absent alike, Tronscan included.
	if config.Absence, err = tronoutbound.NewTronscanWitness(c.tronscanClient(), reference); err != nil {
		return nil, nil, err
	}
	worker, err := tronoutbound.NewSweepWorker(
		store, tronOutboundNode{tronoutbound.NewNodeRPC(c.grpcClient), read}, keys, config)
	if err != nil {
		return nil, nil, err
	}
	planner, err := sweeps.NewPlanner(c.deps.DB, policies, tronoutbound.SweepOwner+"-planner",
		map[uuid.UUID]sweeps.Family{networkID: sweeps.TronFamily{
			Node: read, Network: sweeps.ReferenceNetwork{BlockchainID: networkID, Reference: reference},
			FeeLimitSun: c.cfg.Outbound.FeeLimitSun,
		}})
	if err != nil {
		return nil, nil, err
	}
	return worker, planner, nil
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
	treasury, err := tronoutbound.NewReadNode(c.grpcClient)
	if err != nil {
		return nil, err
	}
	config := c.cfg.Outbound.WorkerConfig(networkID)
	if config.DepositKeys, err = tronoutbound.NewDepositKeys(
		wallet.NewBIP44KeyGenerator(c.cfg.Mnemonic, c.cfg.Passphrase)); err != nil {
		return nil, err
	}
	// An expired payout is signed again only once Tronscan also shows its send absent.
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

// Sends through the outbound node, reads the treasury through the read-only one.
type tronOutboundNode struct {
	*tronoutbound.NodeRPC
	*tronoutbound.ReadNode
}

func (c *tronChain) ValidateTasks(provided []tasks.Task) error {
	if c.bundle == nil || !c.bundle.Ready() {
		return errors.New("canonical Tron runtime is not provisioned")
	}
	expected := append(canonicalScannerTasks("tron", c.bundle.NetworkID().String()),
		treasuryreaders.TronTaskName(c.bundle.NetworkID()), depositrecon.TaskName(c.bundle.NetworkID()),
		c.planTask(c.bundle.NetworkID().String()).Name)
	if history := c.bundle.HistoryTask(); history != nil {
		expected = append(expected, history.Name)
	}
	// Both lanes name their own loops; restating them here is how one goes missing.
	if c.withdrawalWorker != nil {
		expected = append(expected, c.withdrawalWorker.TaskNames(c.cfg.Outbound)...)
	}
	expected = append(expected, outbound.TaskNames(c.sweepTasks())...)
	return validateCanonicalTaskCoverage("Tron", provided, expected)
}

// Written to an immutable runtime-identity row: a wrong value cannot be corrected in place.
func (c *tronChain) canonicalReference() string {
	if c.network() == models.TronMainnet {
		return tronruntime.MainnetReference
	}
	return tronruntime.NileReference
}

func (c *tronChain) DepositAddressSources() (map[uuid.UUID]repositories.DepositAddressSource, error) {
	networkID := chainids.GetTronBlockchainID(c.network())
	return map[uuid.UUID]repositories.DepositAddressSource{networkID: {
		AddressType: "tron_base58check",
		Create: func(ctx context.Context, tx *gorm.DB, id uuid.UUID) (string, error) {
			wallet, err := c.manager.CreateWallet(ctx, tx, id)
			if err != nil {
				return "", err
			}
			return wallet.GetAddress().String(), nil
		},
	}}, nil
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
	if len(out) == 0 {
		return nil
	}
	out = append(out, c.planTask(c.bundle.NetworkID().String()))
	if c.custody != nil {
		out = append(out, c.custody.Task(),
			balanceChecks(depositrecon.Task(c.deps.DB, c.bundle.NetworkID(), depositreaders.Tron(c.solidity))))
	}
	if c.withdrawalWorker != nil {
		out = append(out, reserveCredits(c.withdrawalWorker.Tasks(c.cfg.Outbound))...)
	}
	if history := c.bundle.HistoryTask(); history != nil {
		out = append(out, *history)
	}
	return append(out, c.sweepTasks()...)
}

// The customer addresses' balance checks draw on their own share of the deposit side's credits.
func balanceChecks(task tasks.Task) tasks.Task {
	do := task.Do
	task.Do = func(ctx context.Context) error { return do(credits.BalanceCheck(ctx)) }
	return task
}

func (c *tronChain) sweepTasks() []tasks.Task {
	if c.sweepWorker == nil {
		return nil
	}
	return reserveCredits(append(c.sweepWorker.Tasks(c.cfg.Outbound),
		sweepPlannerTask("tron", c.sweepPlanner, c.cfg.Sweep.PollInterval)))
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
		CoinType:           wallet.TronCoinType,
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
		if status, ok := errors.AsType[*tronscan.StatusError](err); ok {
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
	return fmt.Sprintf("Tron treasury history is not walked: Tronscan at TRONSCAN_BASE_URL serves another network "+
		"(its genesis block ends %s, this %s network's ends %s), so the treasury's balance stays partial; set "+
		"TRONSCAN_BASE_URL to this network's Tronscan API and recreate the api with the new environment",
		hash[56:], strings.ToLower(string(c.network())), want)
}

func (c *tronChain) PublicAssetCapabilities() []repositories.RuntimeAssetCapability {
	if c.bundle == nil {
		return nil
	}
	networkID := chainids.GetTronBlockchainID(c.network())
	capabilities := make([]repositories.RuntimeAssetCapability, 0, 2)
	for _, standard := range []models.AssetStandard{
		models.AssetStandardNative,
		models.AssetStandardTronTRC20,
	} {
		capabilities = append(capabilities, repositories.RuntimeAssetCapability{
			NetworkID:         networkID,
			Standard:          standard,
			DepositEnabled:    c.halt == nil,
			WithdrawalEnabled: c.withdrawalWorker != nil,
			SweepEnabled:      c.sweepWorker != nil,
			SweepAssetKeys:    c.sweepAssetKeys,
		})
	}
	return capabilities
}

func (c *tronChain) TreasuryHalts() []provisioning.TreasuryHalt { return haltList(c.halt) }

func (c *tronChain) SweepSessionOpeners() map[uuid.UUID]SweepSessionOpener {
	if c.bundle == nil {
		return nil
	}
	return plannerOpeners(c.sweepPlanner, c.sweepSkipped, c.bundle.NetworkID())
}

func (c *tronChain) TokenDescribers() map[uuid.UUID]tokenmeta.Describer {
	if c.grpcClient == nil {
		return nil
	}
	return map[uuid.UUID]tokenmeta.Describer{
		chainids.GetTronBlockchainID(c.network()): trontokenmeta.NewTRC20Describer(c.grpcClient.GetRawClient()),
	}
}

// Only vm.supportConstant is readable (GetNodeInfo); vm.saveInternalTx is not, so the docs state it.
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
	return errors.New("the Tron node at TRON_NODE_ADDRESS runs with vm.supportConstant = false, so it answers no " +
		"constant call and payout and sweep fee estimates and token reads fail; set it to true and restart the node")
}

func (c *tronChain) SkippedSweeps() []string {
	if c.sweepSkipped == "" {
		return nil
	}
	return []string{"network tron:" + c.canonicalReference() + ": " + c.sweepSkipped}
}

func (c *tronChain) CoverageGaps() []string {
	gaps := slices.Clone(c.nodeGaps)
	if c.historyGap != "" {
		gaps = append(gaps, c.historyGap)
	}
	if c.pacer != nil {
		if plan := c.planGap(); plan != "" {
			gaps = append(gaps, plan)
		}
	}
	return gaps
}

func (c *tronChain) openTokenReader(ctx context.Context, _ uuid.UUID) (tokenmeta.Describer, func(), error) {
	if err := tronKeyHeaderGate(c.cfg.NodeAPIKeyHeader); err != nil {
		return nil, nil, err
	}
	if err := tronTransportGate(c.cfg.Mode, "TRON_NODE_ADDRESS", c.nodeAddress(), c.nodeTLS(), c.cfg.NodeAPIKey); err != nil {
		return nil, nil, err
	}
	var inner []grpc.UnaryClientInterceptor
	if c.pacer != nil {
		inner = append(inner, c.pacer.UnaryClientInterceptor())
	}
	client, err := tron_grpc.NewTronClient(
		c.nodeAddress(), c.cfg.RPS, c.nodeTLS(), c.cfg.NodeAPIKeyHeader, c.cfg.NodeAPIKey, inner...)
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
	_ PublicAssetCapabilityProvider = (*tronChain)(nil)
	_ SweepSessionOpenerProvider    = (*tronChain)(nil)
	_ SweepSkipReporter             = (*tronChain)(nil)
	_ TokenDescriberProvider        = (*tronChain)(nil)
	_ tokenReaderOpener             = (*tronChain)(nil)
	_ CoverageGapReporter           = (*tronChain)(nil)
	_ TreasuryHaltReporter          = (*tronChain)(nil)
)

// chainsync/runtime's ceiling for a confirmation count.
const tronMaxConfirmations = 10_000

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
		return nodeTransportGate(mode, "TRONSCAN_BASE_URL", raw)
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
		return nodeTransportGate(mode, setting, raw)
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

// The node's freshness probe certifies deposit wallets; Tronscan walks only the treasury.
func tronSweepHistoryGate(hasHistory bool) error {
	if !hasHistory {
		return errors.New(
			"no Tron history lane is composed: the sweep lane selects only deposit " +
				"wallets the node's freshness probe certified, and none runs here")
	}
	return nil
}
