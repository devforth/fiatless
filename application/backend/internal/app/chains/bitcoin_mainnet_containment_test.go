package chains

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"

	"fiatless/internal/bitcoinoutbound"
	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"
)

// These tests pin the U0 containment for Bitcoin's two money-state defects
// (P0.6 and P0.7; docs/V1-DEFINITION-OF-DONE.md). Both strand real money with
// no safe forward move, so mainnet must refuse each lane BEFORE anything is
// composed — and must still ingest deposits, which is the whole point of
// containing the spend lanes rather than the chain.
//
// Delete these tests in the same commit that lands U3's recovery.

const bitcoinContainmentMnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"

// TestMainnetBitcoinOutboundContainmentDecision covers the refusal itself in
// both directions and for both lanes.
func TestMainnetBitcoinOutboundContainmentDecision(t *testing.T) {
	withdrawal := bitcoinConfig{
		Mode: config.ModeMainnet, Outbound: bitcoinoutbound.TaskConfig{Enabled: true}}
	err := refuseMainnetBitcoinOutbound(withdrawal)
	requireContainmentRefusal(t, err, "BITCOIN_OUTBOUND_ENABLED")

	sweep := bitcoinConfig{
		Mode: config.ModeMainnet, Sweep: bitcoinoutbound.SweepSettings{Enabled: true}}
	err = refuseMainnetBitcoinOutbound(sweep)
	requireContainmentRefusal(t, err, "BITCOIN_SWEEP_ENABLED")

	// Deposit-only mainnet composes: leaving coins where they landed is the
	// operator's cost decision, the same rule the other chains follow.
	if err := refuseMainnetBitcoinOutbound(
		bitcoinConfig{Mode: config.ModeMainnet}); err != nil {
		t.Fatalf("mainnet deposit-only Bitcoin was refused: %v", err)
	}
	// Off-mainnet the gate opens for both lanes at once. Nothing there is
	// customer money, and a testnet deployment is where the U3 repair gets
	// exercised.
	both := bitcoinConfig{
		Mode:     config.ModeTestnet,
		Outbound: bitcoinoutbound.TaskConfig{Enabled: true},
		Sweep:    bitcoinoutbound.SweepSettings{Enabled: true},
	}
	if err := refuseMainnetBitcoinOutbound(both); err != nil {
		t.Fatalf("testnet Bitcoin outbound was refused: %v", err)
	}
}

func requireContainmentRefusal(t *testing.T, err error, setting string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "refused on mainnet") {
		t.Fatalf("mainnet %s must refuse startup, got %v", setting, err)
	}
	if !strings.Contains(err.Error(), setting) {
		t.Fatalf("refused with %q, which does not name the setting to change", err)
	}
	if !strings.Contains(err.Error(), "V1-DEFINITION-OF-DONE") {
		t.Fatalf("refusal must name its removal criterion, got %v", err)
	}
}

// TestMainnetBitcoinRefusesBeforeComposingAnything is the reachability half:
// the refusal must land through real Provision, before the runtime is
// composed. Composed-then-refused is not containment — provisioning writes the
// network row, its sweep capability and the custody binding, and a database
// that advertises a lane this process refused to run is how the next reader
// concludes the lane is available.
func TestMainnetBitcoinRefusesBeforeComposingAnything(t *testing.T) {
	for name, lanes := range map[string]map[string]string{
		"withdrawal": {"BITCOIN_OUTBOUND_ENABLED": "true"},
		"sweep":      {"BITCOIN_SWEEP_ENABLED": "true"},
	} {
		t.Run(name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			node := newBitcoinNodeServer(t, bitcoinruntime.MainnetReference)

			chain := newBitcoinContainmentChain(t, db, config.ModeMainnet, node.URL, lanes)
			err := chain.Provision(context.Background())
			// Named per lane, not by a shared prefix: a refusal that fired for
			// the other lane's reason would otherwise read as this one's.
			for setting := range lanes {
				requireContainmentRefusal(t, err, setting)
			}

			if chain.bundle != nil || chain.ingester != nil ||
				chain.withdrawalWorker != nil || chain.sweepWorker != nil {
				t.Fatal("a refused mainnet chain composed part of the runtime")
			}
			if len(chain.Tasks()) != 0 {
				t.Fatal("a refused mainnet chain contributed tasks")
			}
			if caps := chain.PublicAssetCapabilities(); len(caps) != 0 {
				t.Fatalf("a refused mainnet chain advertised %v", caps)
			}
			// The node was never asked to identify itself, and provisioning
			// never ran: both are downstream of the refusal.
			if calls := node.calls(); len(calls) != 0 {
				t.Fatalf("a refused mainnet chain called the node: %v", calls)
			}
			var identities int64
			if err := db.Model(&models.ChainRuntimeIdentity{}).
				Where("blockchain_id = ?", constants.GetBitcoinBlockchainID(models.BitcoinMainnet)).
				Count(&identities).Error; err != nil {
				t.Fatal(err)
			}
			if identities != 0 {
				t.Fatal("a refused mainnet chain provisioned its canonical network identity")
			}
		})
	}
}

// TestMainnetBitcoinDepositOnlyProvisions is the positive direction for the
// property the containment must NOT break: mainnet deposit ingestion.
//
// It runs the real Provision end to end against a real database and a node
// that answers Bitcoin Core's JSON-RPC, and asserts the scanner and UTXO
// ingester are scheduled while neither money lane is — with the public
// capability saying exactly that.
func TestMainnetBitcoinDepositOnlyProvisions(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.MainnetReference)
	chain := newBitcoinContainmentChain(t, db, config.ModeMainnet, node.URL, nil)
	seedBitcoinSignerBinding(t, db, chain)

	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("mainnet deposit-only Bitcoin failed to provision: %v", err)
	}
	if chain.bundle == nil || chain.ingester == nil {
		t.Fatal("mainnet deposit ingestion did not compose")
	}
	if chain.withdrawalWorker != nil || chain.sweepWorker != nil {
		t.Fatal("a contained mainnet chain composed a money lane")
	}
	tasks := taskNames(chain)
	requireTask(t, tasks, "bitcoin-utxo-ingest-")
	requireNoTask(t, tasks, "withdrawal")
	requireNoTask(t, tasks, "sweep")
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("mainnet deposit-only schedule failed its own coverage check: %v", err)
	}

	caps := chain.PublicAssetCapabilities()
	if len(caps) != 1 {
		t.Fatalf("expected one Bitcoin capability, got %v", caps)
	}
	if !caps[0].DepositEnabled {
		t.Fatal("mainnet Bitcoin stopped admitting deposits")
	}
	if caps[0].WithdrawalEnabled || caps[0].SweepEnabled {
		t.Fatalf("a contained mainnet chain advertised a money lane: %v", caps[0])
	}
	// The capability the DATABASE advertises must agree: provisioning writes
	// sweep_enabled onto the native asset's state, and every sweep claim query
	// reads it.
	var sweepEnabled bool
	if err := db.Raw(`
		SELECT s.sweep_enabled FROM chain_asset_states s
		  JOIN chain_assets a ON a.id = s.chain_asset_id
		 WHERE s.blockchain_id = ? AND a.standard = 'native'
	`, constants.GetBitcoinBlockchainID(models.BitcoinMainnet)).Row().
		Scan(&sweepEnabled); err != nil {
		t.Fatal(err)
	}
	if sweepEnabled {
		t.Fatal("mainnet provisioning advertised a consolidation lane it refuses to run")
	}
}

// TestTestnetBitcoinComposesBothMoneyLanes proves the containment is not stuck
// shut. The same configuration mainnet refuses composes and schedules both
// lanes off-mainnet, through the same Provision.
func TestTestnetBitcoinComposesBothMoneyLanes(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
	chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, map[string]string{
		"BITCOIN_OUTBOUND_ENABLED": "true",
		"BITCOIN_SWEEP_ENABLED":    "true",
	})

	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("testnet Bitcoin failed to provision: %v", err)
	}
	if chain.withdrawalWorker == nil || chain.sweepWorker == nil {
		t.Fatal("testnet Bitcoin composed no money lane")
	}
	tasks := taskNames(chain)
	requireTask(t, tasks, "canonical-bitcoin-withdrawal-broadcast")
	requireTask(t, tasks, "canonical-bitcoin-sweep-execute")
	if err := chain.ValidateTasks(chain.Tasks()); err != nil {
		t.Fatalf("testnet schedule failed its own coverage check: %v", err)
	}
	caps := chain.PublicAssetCapabilities()
	if len(caps) != 1 || !caps[0].WithdrawalEnabled || !caps[0].SweepEnabled {
		t.Fatalf("testnet Bitcoin advertised %v", caps)
	}
}

// taskNames reads the schedule any chain module publishes, so a family's
// composition test asserts against the same list the task runner is handed.
func taskNames(chain interface{ Tasks() []tasks.Task }) []string {
	var names []string
	for _, task := range chain.Tasks() {
		names = append(names, task.Name)
	}
	return names
}

func requireTask(t *testing.T, names []string, fragment string) {
	t.Helper()
	for _, name := range names {
		if strings.Contains(name, fragment) {
			return
		}
	}
	t.Fatalf("no scheduled task matches %q: %v", fragment, names)
}

func requireNoTask(t *testing.T, names []string, fragment string) {
	t.Helper()
	for _, name := range names {
		if strings.Contains(name, fragment) {
			t.Fatalf("task %q was scheduled; %q must not be", name, fragment)
		}
	}
}

// configureBitcoinChain builds a chain from the deployment's own environment but
// stops BEFORE Init, so the caller can run Init itself — which is the whole
// point whenever Init is the thing being raced or restarted.
func configureBitcoinChain(t *testing.T, nodeURL string, lanes map[string]string) *bitcoinChain {
	t.Helper()
	env := map[string]string{
		"BITCOIN_WALLET_MNEMONIC":   bitcoinContainmentMnemonic,
		"BITCOIN_NODE_URL":          nodeURL,
		"BITCOIN_CANONICAL_ENABLED": "true",
	}
	for key, value := range lanes {
		env[key] = value
	}
	chain := &bitcoinChain{}
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: chain.Config(), Lookuper: envconfig.MapLookuper(env),
	}); err != nil {
		t.Fatalf("process Bitcoin configuration: %v", err)
	}
	return chain
}

// newBitcoinContainmentChain builds a chain the way startup does: environment
// through envconfig, then Init. Every default a lane validates against — poll
// intervals, lease durations, confirmation depth — is therefore the deployed
// one rather than a value restated in a fixture.
func newBitcoinContainmentChain(
	t *testing.T, db *gorm.DB, mode config.Mode, nodeURL string, lanes map[string]string,
) *bitcoinChain {
	t.Helper()
	chain := configureBitcoinChain(t, nodeURL, lanes)
	if err := initBitcoinChain(chain, db, mode); err != nil {
		t.Fatalf("initialize Bitcoin chain: %v", err)
	}
	return chain
}

// initBitcoinChain is startup's own call, as a value rather than a fixture
// assertion: a test that races Init or expects it to REFUSE needs the error, not
// a t.Fatal from inside a helper on another goroutine.
func initBitcoinChain(chain *bitcoinChain, db *gorm.DB, mode config.Mode) error {
	enabled, err := chain.Init(Deps{
		Context: context.Background(), Mode: mode,
		DB: db, Repos: repositories.NewRepositories(db),
	})
	if err != nil {
		return err
	}
	if !enabled {
		return errors.New("the Bitcoin chain reported itself disabled")
	}
	return nil
}

// seedBitcoinSignerBinding registers the custody identity mainnet provisioning
// requires. Mainnet never invents one — chain_signer_bindings is immutable and
// records where funds actually are — so a deposit-only mainnet fixture must
// provide it or fail for a reason that has nothing to do with containment.
func seedBitcoinSignerBinding(t *testing.T, db *gorm.DB, chain *bitcoinChain) {
	t.Helper()
	binding, err := chain.signerBinding()
	if err != nil {
		t.Fatalf("derive Bitcoin signer binding: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by,
			change_reason, created_at
		) VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, 'test', ?, CURRENT_TIMESTAMP)
	`, constants.GetBitcoinBlockchainID(models.BitcoinMainnet), binding.Profile,
		binding.DerivationScheme, int64(binding.CoinType), binding.MainAddress,
		binding.MainDerivationPath, binding.ChangeReason).Error; err != nil {
		t.Fatalf("seed Bitcoin signer binding: %v", err)
	}
}

// bitcoinNodeServer answers the read methods canonical provisioning issues. It
// records every method so a test can prove the node was never consulted.
type bitcoinNodeServer struct {
	*httptest.Server
	recorded chan string
}

const bitcoinNodeTip = 800000

func newBitcoinNodeServer(t *testing.T, genesisPrefix string) *bitcoinNodeServer {
	t.Helper()
	server := &bitcoinNodeServer{recorded: make(chan string, 64)}
	genesis := genesisPrefix + strings.Repeat("a", 64-len(genesisPrefix))
	server.Server = httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			var request struct {
				Method string `json:"method"`
				Params []any  `json:"params"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode node request: %v", err)
				return
			}
			select {
			case server.recorded <- request.Method:
			default:
			}
			result, err := bitcoinNodeResult(genesis, request.Method, request.Params)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"result": result, "error": nil})
		}))
	t.Cleanup(server.Close)
	return server
}

func (s *bitcoinNodeServer) calls() []string {
	var methods []string
	for {
		select {
		case method := <-s.recorded:
			methods = append(methods, method)
		default:
			return methods
		}
	}
}

func bitcoinNodeResult(genesis, method string, params []any) (any, error) {
	switch method {
	case "getblockcount":
		return bitcoinNodeTip, nil
	case "getnetworkinfo":
		return map[string]any{"version": 250000}, nil
	case "getblockchaininfo":
		return map[string]any{"pruned": false}, nil
	case "getblockhash":
		height, ok := params[0].(float64)
		if !ok {
			return nil, fmt.Errorf("getblockhash without a height")
		}
		return bitcoinNodeHash(genesis, uint64(height)), nil
	case "getblock":
		hash, _ := params[0].(string)
		height, err := bitcoinNodeHeight(genesis, hash)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"hash": hash, "height": height, "time": 1700000000,
			"previousblockhash": bitcoinNodeHash(genesis, height-1),
			"tx":                []any{},
		}, nil
	}
	return nil, fmt.Errorf("unexpected node method %q", method)
}

func bitcoinNodeHash(genesis string, height uint64) string {
	if height == 0 {
		return genesis
	}
	return fmt.Sprintf("%064x", height)
}

func bitcoinNodeHeight(genesis, hash string) (uint64, error) {
	if hash == genesis {
		return 0, nil
	}
	height, err := strconv.ParseUint(strings.TrimLeft(hash, "0"), 16, 64)
	if err != nil {
		return 0, fmt.Errorf("unknown block hash %q", hash)
	}
	return height, nil
}
