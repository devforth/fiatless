package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The CAIP-2 reference is the truncated genesis hash, so another genesis is a node on the wrong network.
func bitcoinGenesisNode(t *testing.T, genesisPrefix string) string {
	t.Helper()
	node := httptest.NewServer(bitcoinGenesisHandler(t, genesisPrefix))
	t.Cleanup(node.Close)
	return node.URL
}

func bitcoinGenesisHandler(t *testing.T, genesisPrefix string) http.Handler {
	t.Helper()
	genesis := genesisPrefix + strings.Repeat("0", 64-len(genesisPrefix))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string          `json:"method"`
			Params []any           `json:"params"`
			ID     json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		var result any
		switch request.Method {
		case "getblockcount":
			result = testutil.BitcoinAnchorTip(false)
		case "getnetworkinfo":
			result = map[string]any{"version": 250000}
		case "getblockchaininfo":
			result = map[string]any{"pruned": false}
		case "getblockhash":
			height, ok := request.Params[0].(float64)
			if !ok {
				t.Errorf("getblockhash without a height: %v", request.Params)
				break
			}
			result = compositionBlockHash(genesis, uint64(height))
		case "getblock":
			// Provisioning proves the anchor's header; every other height is answered unproven.
			hash, _ := request.Params[0].(string)
			if _, anchor, header := testutil.BitcoinAnchor(false); hash == anchor {
				result = header
				break
			}
			height, err := compositionBlockHeight(genesis, hash)
			if err != nil {
				t.Errorf("getblock for an unknown hash %q", hash)
				break
			}
			result = map[string]any{
				"hash": hash, "height": height, "time": 1700000000,
				"previousblockhash": compositionBlockHash(genesis, height-1),
				"tx":                []any{},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": result, "error": nil, "id": request.ID,
		})
	})
}

// envconfig reads os.Getenv directly, so this needs t.Setenv and cannot run in parallel.
// Returns the owner connection, for staging rows the runtime role cannot write.
func composeEnvironment(t *testing.T, nodeURL string) *gorm.DB {
	t.Helper()
	admin := testutil.NewPostgresDB(t)
	t.Setenv("DATABASE_DSN", testutil.PostgresVerifiedRoleDSN(t, admin, testutil.PostgresRuntimeRole))
	t.Setenv("MODE", string(config.ModeTestnet))
	t.Setenv("API_AUTH_KEYS_JSON", compositionTestAPIKeys())
	t.Setenv("WEBHOOK_SIGNING_KEY", strings.Repeat("A", 43))
	// Local fake nodes: the shipped 10 reads a second only paces each start (internal/httpclient tests the limiter).
	for _, setting := range []string{"ETHEREUM_RPS", "BSC_RPS", "TRON_RPS"} {
		t.Setenv(setting, "1000")
	}
	// The only configured chain: every other one reports enabled=false without a mnemonic.
	t.Setenv("BITCOIN_WALLET_MNEMONIC", compositionMnemonic)
	t.Setenv("BITCOIN_NODE_URL", nodeURL)
	// Every network requires one; a closed local port, never a public index.
	t.Setenv("BITCOIN_HISTORY_INDEX_URL", "http://127.0.0.1:1")
	return admin
}

// What matters is that the misconfigured chain cannot move money, not that the process dies.
func TestAMisconfiguredChainIsInertAndTheProcessSurvivesIt(t *testing.T) {
	const signetGenesis = "00000008819873e925422c1ff0f99f7c"

	t.Run("a node on another network composes nothing", func(t *testing.T) {
		composeEnvironment(t, bitcoinGenesisNode(t, "deadbeef"))
		cfg, err := config.LoadConfig()
		if err != nil {
			t.Fatalf("load the configuration: %v", err)
		}

		application, err := New(context.Background(), cfg)
		if err != nil {
			t.Fatalf("app.New killed the process over one chain: %v. Every other "+
				"chain in a deployment would be down with it", err)
		}
		if application == nil {
			t.Fatal("app.New returned no error and no App")
		}
		t.Cleanup(func() { _ = application.Scheduler.Shutdown() })

		// Every consumer reads a.Chains, so an absent chain schedules no work and issues no address.
		if len(application.Chains) != 0 {
			t.Fatalf("a chain whose node serves another network composed anyway: %d "+
				"chains are live", len(application.Chains))
		}

		if len(application.ChainFailures) != 1 {
			t.Fatalf("ChainFailures = %#v, want exactly the one chain that failed",
				application.ChainFailures)
		}
		failure := application.ChainFailures[0]
		if failure.Chain != "Bitcoin" {
			t.Fatalf("the recorded failure names %q, not the chain that failed",
				failure.Chain)
		}
		if failure.Err == nil || !strings.Contains(failure.Err.Error(), "provision") {
			t.Fatalf("the recorded reason %v does not name the provisioning step",
				failure.Err)
		}

		if err := application.StartTasks(); err != nil {
			t.Fatalf("StartTasks failed after a chain did not compose: %v", err)
		}
	})

	// Positive control: without it the case above passes when app.New composes nothing at all.
	t.Run("the same harness composes when the node is right", func(t *testing.T) {
		composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
		cfg, err := config.LoadConfig()
		if err != nil {
			t.Fatalf("load the configuration: %v", err)
		}

		application, err := New(context.Background(), cfg)
		if err != nil {
			t.Fatalf("app.New refused a correctly configured deployment: %v. The "+
				"case above would then prove nothing", err)
		}
		if application == nil {
			t.Fatal("app.New returned no error and no App")
		}
		t.Cleanup(func() { _ = application.Scheduler.Shutdown() })

		if len(application.Chains) != 1 {
			t.Fatalf("composed %d chains on a correct configuration, want 1",
				len(application.Chains))
		}
		if len(application.ChainFailures) != 0 {
			t.Fatalf("a correct configuration recorded failures: %#v",
				application.ChainFailures)
		}

		if err := application.StartTasks(); err != nil {
			t.Fatalf("StartTasks failed on a composed application: %v", err)
		}
		jobs := application.Scheduler.Jobs()
		if len(jobs) == 0 {
			t.Fatal("StartTasks registered no jobs, so the case above is not being " +
				"compared against a deployment that would otherwise schedule work")
		}
		// The runner was handed the database: each recurring lane's first run records its heartbeat there.
		var heartbeats int64
		for deadline := time.Now().Add(30 * time.Second); heartbeats == 0 && time.Now().Before(deadline); {
			time.Sleep(50 * time.Millisecond)
			if err := application.Repositories.DB.Raw(`SELECT count(*) FROM task_health`).
				Scan(&heartbeats).Error; err != nil {
				t.Fatal(err)
			}
		}
		if heartbeats == 0 {
			t.Fatal("no lane recorded a heartbeat: the task runner has no database")
		}
	})
}

func compositionTestAPIKeys() string {
	secret := "composition-root-test-secret-" + uuid.NewString()
	digest := sha256.Sum256([]byte(secret))
	readiness := sha256.Sum256([]byte(ReadinessAPIKey))
	return fmt.Sprintf(
		`[{"id":"composition-test","sha256":%q,"scopes":["ledger:read"]},`+
			`{"id":"readiness","sha256":%q,"scopes":["admin:metrics"]}]`,
		hex.EncodeToString(digest[:]), hex.EncodeToString(readiness[:]))
}

func compositionBlockHash(genesis string, height uint64) string {
	if anchorHeight, anchor, _ := testutil.BitcoinAnchor(false); height == anchorHeight {
		return anchor
	}
	if height == 0 {
		return genesis
	}
	return fmt.Sprintf("%064x", height)
}

func compositionBlockHeight(genesis, hash string) (uint64, error) {
	if hash == genesis {
		return 0, nil
	}
	height, err := strconv.ParseUint(strings.TrimLeft(hash, "0"), 16, 64)
	if err != nil {
		return 0, fmt.Errorf("unknown block hash %q", hash)
	}
	return height, nil
}

// Answers like a provider over its monthly allowance; getGenesisHash is provisioning's first call.
func refusingSolanaNode(t *testing.T) string {
	t.Helper()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": request.ID,
			"error": map[string]any{
				"code": 429, "message": "Monthly capacity limit exceeded",
			},
		})
	}))
	t.Cleanup(node.Close)
	return node.URL
}

func TestOneChainsProviderDoesNotStopTheOthers(t *testing.T) {
	const signetGenesis = "00000008819873e925422c1ff0f99f7c"
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))

	t.Setenv("SOLANA_WALLET_MNEMONIC", compositionMnemonic)
	t.Setenv("SOLANA_NODE_URL", refusingSolanaNode(t))

	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load the configuration: %v", err)
	}
	application, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("one chain's provider took the whole composition down: %v", err)
	}
	t.Cleanup(func() { _ = application.Scheduler.Shutdown() })

	var composed []string
	for _, chain := range application.Chains {
		composed = append(composed, chain.Name())
	}
	if len(composed) != 1 || composed[0] != "Bitcoin" {
		t.Fatalf("composed %v, want only Bitcoin: the healthy chain must survive "+
			"the unhealthy one, and the unhealthy one must not compose", composed)
	}
	if len(application.ChainFailures) != 1 ||
		application.ChainFailures[0].Chain != "Solana" {
		t.Fatalf("ChainFailures = %#v, want exactly Solana", application.ChainFailures)
	}
	if reason := application.ChainFailures[0].Err.Error(); !strings.Contains(
		reason, "Monthly capacity limit exceeded") {
		t.Fatalf("the recorded reason %q does not carry what the provider said, "+
			"which is the only thing that tells an operator to go top up", reason)
	}

	if err := application.StartTasks(); err != nil {
		t.Fatalf("StartTasks failed while one chain was degraded: %v", err)
	}
	if len(application.Scheduler.Jobs()) == 0 {
		t.Fatal("no job was scheduled, so 'the others keep running' is unproven")
	}
}
