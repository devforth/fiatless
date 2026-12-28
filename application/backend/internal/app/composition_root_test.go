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
	"github.com/devforth/fiatless/application/backend/internal/outbound"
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
			result = 2000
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
			hash, _ := request.Params[0].(string)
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

// A chain whose node answers composes alone, schedules its work, and each recurring lane records its heartbeat.
func TestAConfiguredChainComposesAndRecordsItsHeartbeats(t *testing.T) {
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load the configuration: %v", err)
	}

	application, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("app.New refused a correctly configured deployment: %v", err)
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
		t.Fatal("StartTasks registered no jobs")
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
}

// HOLD_PAYMENTS reaches the confirmations and the claims; unset, nothing is held.
func TestHoldPaymentsIsOffUntilItsSettingSaysOtherwise(t *testing.T) {
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	t.Cleanup(func() { outbound.HoldPayments.Store(false) })
	start := func() bool {
		t.Helper()
		cfg, err := config.LoadConfig()
		if err != nil {
			t.Fatalf("load the configuration: %v", err)
		}
		application, err := New(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		_ = application.Scheduler.Shutdown()
		return outbound.HoldPayments.Load()
	}
	if start() {
		t.Fatal("a start without HOLD_PAYMENTS holds payments")
	}
	t.Setenv("HOLD_PAYMENTS", "true")
	if !start() {
		t.Fatal("HOLD_PAYMENTS=true did not reach the lanes")
	}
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
