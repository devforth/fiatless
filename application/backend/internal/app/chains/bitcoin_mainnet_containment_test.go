package chains

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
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

func TestMainnetBitcoinOutboundContainmentDecision(t *testing.T) {
	t.Parallel()
	withdrawal := bitcoinConfig{
		Mode: config.ModeMainnet, Outbound: bitcoinoutbound.TaskConfig{Enabled: true}}
	err := refuseMainnetBitcoinOutbound(withdrawal)
	requireContainmentRefusal(t, err, "BITCOIN_OUTBOUND_ENABLED")

	sweep := bitcoinConfig{
		Mode: config.ModeMainnet, Sweep: bitcoinoutbound.SweepSettings{Enabled: true}}
	err = refuseMainnetBitcoinOutbound(sweep)
	requireContainmentRefusal(t, err, "BITCOIN_SWEEP_ENABLED")

	if err := refuseMainnetBitcoinOutbound(
		bitcoinConfig{Mode: config.ModeMainnet}); err != nil {
		t.Fatalf("mainnet deposit-only Bitcoin was refused: %v", err)
	}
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
	for _, want := range []string{
		"not been accepted on signet since September 2026 (Bitcoin payouts never were)",
		"BITCOIN_OUTBOUND_ENABLED and BITCOIN_SWEEP_ENABLED",
		"a release lifts this refusal once that re-acceptance passes",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not name %q, its cause and the operator's way out", err, want)
		}
	}
}

func TestMainnetBitcoinRefusesBeforeComposingAnything(t *testing.T) {
	t.Parallel()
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
			// Named per lane: a refusal for the other lane's reason must not pass as this one's.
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

// Empty, wallet history would ask Blockstream's public Esplora about every deposit address this install owns.
func TestMainnetBitcoinRefusesAnEmptyHistoryIndex(t *testing.T) {
	t.Parallel()
	for name, lanes := range map[string]map[string]string{
		"empty": {"BITCOIN_HISTORY_INDEX_URL": ""}, "blank": {"BITCOIN_HISTORY_INDEX_URL": "  "},
	} {
		t.Run(name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			node := newBitcoinNodeServer(t, bitcoinruntime.MainnetReference)
			chain := newBitcoinContainmentChain(t, db, config.ModeMainnet, node.URL, lanes)
			seedBitcoinSignerBinding(t, db, chain)

			err := chain.Provision(context.Background())
			for _, want := range []string{"BITCOIN_HISTORY_INDEX_URL", "Blockstream",
				"recreate the api with the new environment"} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("mainnet Bitcoin with no history index = %v, want a refusal naming %q", err, want)
				}
			}
			if chain.bundle != nil || chain.esplora != nil || len(chain.Tasks()) != 0 {
				t.Fatal("a refused mainnet chain composed part of the runtime")
			}
			if calls := node.calls(); len(calls) != 0 {
				t.Fatalf("a refused mainnet chain called the node: %v", calls)
			}
		})
	}
	// Testnet keeps its fallback.
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
	if err := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL,
		map[string]string{"BITCOIN_HISTORY_INDEX_URL": ""}).Provision(
		context.Background()); err != nil {
		t.Fatalf("testnet Bitcoin with no history index was refused: %v", err)
	}
}

func TestMainnetBitcoinDepositOnlyProvisions(t *testing.T) {
	t.Parallel()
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

func TestTestnetBitcoinComposesBothMoneyLanes(t *testing.T) {
	t.Parallel()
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

// Stops before Init, for tests that race or restart Init themselves.
func configureBitcoinChain(t *testing.T, nodeURL string, lanes map[string]string) *bitcoinChain {
	t.Helper()
	env := map[string]string{
		"BITCOIN_WALLET_MNEMONIC": mainnetTestMnemonic,
		"BITCOIN_NODE_URL":        nodeURL,
		// Mainnet refuses an empty one; a closed local port, never a public index.
		"BITCOIN_HISTORY_INDEX_URL": "http://127.0.0.1:1",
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

// Returns the error: racing tests cannot t.Fatal from another goroutine.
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

// The binding the chain's own seed derives, as its first start or bind-treasury would write it.
func seedBitcoinSignerBinding(t *testing.T, db *gorm.DB, chain *bitcoinChain) {
	t.Helper()
	seedSignerBinding(t, db, constants.GetBitcoinBlockchainID(models.BitcoinMainnet),
		chain)
}

type bitcoinNodeServer struct {
	*httptest.Server
	recorded chan string
}

const bitcoinNodeTip = 800000

// Mainnet proves the anchor it provisions on, so its tip sits the reorg depth (5) past its real checkpoint block, served
// as Core does at verbosity 1: chainsync/bitcoin's checkpoint, 975,744.
const (
	mainnetCheckpointHeight = 975_744
	mainnetCheckpointHeader = "00800820d8d0cab226457cc80a9c4fdc0aa45c33090948b566d001000000000000000000bf9072bf5d103441e0" +
		"e44e084403b61cebd2303fbfa75b681273e699076b00a47aebf76a7316021700d87f1c"
)

func mainnetCheckpoint() (string, map[string]any) {
	raw, err := hex.DecodeString(mainnetCheckpointHeader)
	var header wire.BlockHeader
	if err != nil || header.Deserialize(bytes.NewReader(raw)) != nil {
		panic("the checkpoint header is not 80 bytes of header")
	}
	hash := header.BlockHash().String()
	return hash, map[string]any{
		"hash": hash, "height": mainnetCheckpointHeight, "version": header.Version, "time": header.Timestamp.Unix(),
		"merkleroot": header.MerkleRoot.String(), "nonce": header.Nonce, "bits": fmt.Sprintf("%08x", header.Bits),
		"previousblockhash": header.PrevBlock.String(), "tx": []any{},
	}
}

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
	mainnet := strings.HasPrefix(genesis, bitcoinruntime.MainnetReference)
	checkpoint, checkpointHeader := mainnetCheckpoint()
	switch method {
	case "getblockcount":
		if mainnet {
			return mainnetCheckpointHeight + 5, nil
		}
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
		if mainnet && height == mainnetCheckpointHeight {
			return checkpoint, nil
		}
		return bitcoinNodeHash(genesis, uint64(height)), nil
	case "getblock":
		hash, _ := params[0].(string)
		if mainnet && hash == checkpoint {
			return checkpointHeader, nil
		}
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
