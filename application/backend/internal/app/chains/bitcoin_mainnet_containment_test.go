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

	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// An index on the node's own network is the only history source: empty, every wallet's history could never complete.
func TestBitcoinRefusesAnEmptyHistoryIndexOnEveryNetwork(t *testing.T) {
	t.Parallel()
	for name, lanes := range map[string]map[string]string{
		"empty": {"BITCOIN_HISTORY_INDEX_URL": ""}, "blank": {"BITCOIN_HISTORY_INDEX_URL": "  "},
	} {
		for mode, reference := range map[config.Mode]string{
			config.ModeMainnet: bitcoinruntime.MainnetReference, config.ModeTestnet: bitcoinruntime.SignetReference,
		} {
			t.Run(name+" on "+string(mode), func(t *testing.T) {
				db := testutil.NewPostgresDB(t)
				seedBuiltinBindingNetworks(t, db)
				node := newBitcoinNodeServer(t, reference)
				chain := newBitcoinContainmentChain(t, db, mode, node.URL, lanes)
				seedBitcoinSignerBinding(t, db, chain)

				err := chain.Provision(context.Background())
				for _, want := range []string{"BITCOIN_HISTORY_INDEX_URL", "Esplora",
					"recreate the api with the new environment"} {
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("%s Bitcoin with no history index = %v, want a refusal naming %q", mode, err, want)
					}
				}
				if chain.bundle != nil || chain.esplora != nil || len(chain.Tasks()) != 0 {
					t.Fatal("a refused chain composed part of the runtime")
				}
				if calls := node.calls(); len(calls) != 0 {
					t.Fatalf("a refused chain called the node: %v", calls)
				}
			})
		}
	}
}

// MODE GO-3: Bitcoin pays out and consolidates on mainnet as on signet; with payouts off it still consolidates, since
// the network's Auto sweep row is the only off.
func TestBitcoinComposesItsMoneyLanesInBothModes(t *testing.T) {
	t.Parallel()
	for mode, reference := range map[config.Mode]string{
		config.ModeMainnet: bitcoinruntime.MainnetReference, config.ModeTestnet: bitcoinruntime.SignetReference,
	} {
		for _, payouts := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s payouts=%t", mode, payouts), func(t *testing.T) {
				t.Parallel()
				db := testutil.NewPostgresDB(t)
				seedBuiltinBindingNetworks(t, db)
				node := newBitcoinNodeServer(t, reference)
				chain := newBitcoinContainmentChain(t, db, mode, node.URL, map[string]string{
					"BITCOIN_OUTBOUND_ENABLED": strconv.FormatBool(payouts)})
				if mode == config.ModeMainnet {
					seedBitcoinSignerBinding(t, db, chain)
				}

				if err := chain.Provision(context.Background()); err != nil {
					t.Fatalf("%s Bitcoin failed to provision: %v", mode, err)
				}
				if (chain.withdrawalWorker != nil) != payouts || chain.sweepWorker == nil {
					t.Fatalf("%s Bitcoin composed payouts=%t consolidation=%t, want payouts=%t and consolidation", mode,
						chain.withdrawalWorker != nil, chain.sweepWorker != nil, payouts)
				}
				tasks := taskNames(chain)
				requireTask(t, tasks, "canonical-bitcoin-sweep-execute")
				if payouts {
					requireTask(t, tasks, "canonical-bitcoin-withdrawal-broadcast")
				} else {
					requireNoTask(t, tasks, "withdrawal")
				}
				if err := chain.ValidateTasks(chain.Tasks()); err != nil {
					t.Fatalf("%s schedule failed its own coverage check: %v", mode, err)
				}
				caps := chain.PublicAssetCapabilities()
				if len(caps) != 1 || !caps[0].DepositEnabled || caps[0].WithdrawalEnabled != payouts ||
					!caps[0].SweepEnabled {
					t.Fatalf("%s Bitcoin advertised %v", mode, caps)
				}
			})
		}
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
		// Every network refuses an empty one; a closed local port, never a public index.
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

// The binding the chain's own seed derives, as its first start writes it.
func seedBitcoinSignerBinding(t *testing.T, db *gorm.DB, chain *bitcoinChain) {
	t.Helper()
	seedSignerBinding(t, db, constants.GetBitcoinBlockchainID(models.BitcoinMainnet),
		chain)
}

type bitcoinNodeServer struct {
	*httptest.Server
	recorded chan string
}

const bitcoinNodeTip = 2014 + 5

// The network's real anchor block, which every network proves before it provisions on it.
func bitcoinNodeAnchor(genesis string) (uint64, string, map[string]any) {
	return testutil.BitcoinAnchor(strings.HasPrefix(genesis, bitcoinruntime.MainnetReference))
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
	anchorHeight, _, anchorHeader := bitcoinNodeAnchor(genesis)
	switch method {
	case "getblockcount":
		return anchorHeight + 5, nil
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
		if hash == anchorHeader["hash"] {
			return anchorHeader, nil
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
	if anchorHeight, anchor, _ := bitcoinNodeAnchor(genesis); height == anchorHeight {
		return anchor
	}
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
