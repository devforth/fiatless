package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// bitcoinGenesisNode is the smallest node that can make a canonical Bitcoin
// Provision either succeed or fail, depending on one value.
//
// The CAIP-2 reference IS the truncated genesis hash, so serving a different
// genesis is exactly what a deployment pointed at the wrong network looks like —
// a copy-pasted node URL, or a provider endpoint that changed underneath it.
func bitcoinGenesisNode(t *testing.T, genesisPrefix string) string {
	t.Helper()
	genesis := genesisPrefix + strings.Repeat("0", 64-len(genesisPrefix))
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string          `json:"method"`
			Params []any           `json:"params"`
			ID     json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		var result any
		switch request.Method {
		case "getblockcount":
			result = compositionNodeTip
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
			// Provisioning reads the bootstrap anchor header, so the stub has to
			// answer for an arbitrary height rather than only for genesis.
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
	}))
	t.Cleanup(node.Close)
	return node.URL
}

// composeEnvironment sets the process environment app.New reads. envconfig
// reads os.Getenv directly rather than an injectable lookuper, which is why this
// has to be t.Setenv and why the test cannot run in parallel.
func composeEnvironment(t *testing.T, nodeURL string) {
	t.Helper()
	admin := testutil.NewPostgresDB(t)
	// The DSN user must be exactly fiatless_runtime: config.DatabaseConfig
	// refuses any other role, and production connects as that role too.
	t.Setenv("DATABASE_DSN", testutil.PostgresRoleDSN(t, admin, testutil.PostgresRuntimeRole))
	t.Setenv("MODE", string(config.ModeTestnet))
	// A real key set: config.Validate builds the verifier and refuses an absent
	// or unsafe one before the server starts, so this is required to reach any
	// chain composition at all. The digest is of a throwaway secret that exists
	// only inside this test binary.
	t.Setenv("API_AUTH_KEYS_JSON", compositionTestAPIKeys())
	// The cursor key is a separate secret by design — it is never reused as an
	// API credential — and must be an unpadded base64url 32-byte value.
	t.Setenv("API_CURSOR_HMAC_KEY", compositionTestCursorKey(t))
	// Bitcoin is the only chain configured. Every other chain reports
	// enabled=false without a mnemonic, so this keeps the test about one lane.
	t.Setenv("BITCOIN_WALLET_MNEMONIC",
		"abandon abandon abandon abandon abandon abandon "+
			"abandon abandon abandon abandon abandon about")
	t.Setenv("BITCOIN_NODE_URL", nodeURL)
	t.Setenv("BITCOIN_CANONICAL_ENABLED", "true")
}

// TestUnsafeConfigurationRefusesBeforeTasksOrListenersStart is the first test to
// call app.New at all (R0).
//
// The ordering in cmd/fiatless/main.go is the whole safety argument:
//
//	application, err := app.New(ctx, cfg)   // ← refuses here
//	if err != nil { log.Fatalf(...) }
//	application.StartTasks()                 // ← never reached
//	server.New(application).Run(ctx)         // ← never reached
//
// So "unsafe configurations fail before any listener or money task starts" is
// enforced entirely by app.New returning an error. Nothing executed that until
// now: every composition test in this repository enters at the chain's own
// envconfig → Init → Provision sequence, one level below the seam where tasks
// are registered and the HTTP listener is mounted.
//
// Both halves run the same harness and differ in one value — the genesis hash
// the node serves — so the refusal is demonstrably the only difference.
func TestUnsafeConfigurationRefusesBeforeTasksOrListenersStart(t *testing.T) {
	// Bitcoin signet's real truncated genesis, which is what a testnet
	// deployment's CAIP-2 reference is.
	const signetGenesis = "00000008819873e925422c1ff0f99f7c"

	t.Run("a node on another network refuses", func(t *testing.T) {
		composeEnvironment(t, bitcoinGenesisNode(t, "deadbeef"))
		cfg, err := config.LoadConfig()
		if err != nil {
			t.Fatalf("load the configuration: %v", err)
		}

		application, err := New(context.Background(), cfg)
		if err == nil {
			t.Fatal("app.New accepted a Bitcoin node serving another network's " +
				"genesis. main.go would then call StartTasks and mount the HTTP " +
				"listener over a runtime ingesting the wrong chain")
		}
		// A nil App is what makes the refusal structural rather than advisory:
		// main.go's next statement is application.StartTasks(), so there is
		// nothing to start tasks on.
		if application != nil {
			t.Fatal("a refused composition returned a usable App, so StartTasks " +
				"and the listener are reachable after the refusal")
		}
		if !strings.Contains(err.Error(), "provision") {
			t.Fatalf("refusal %q does not name the provisioning step an operator "+
				"has to act on", err)
		}
	})

	// The positive control. Without it the test above would pass if app.New
	// refused EVERYTHING — including a correct configuration — which is a broken
	// deployment that looks like a working guard.
	t.Run("the same harness composes when the node is right", func(t *testing.T) {
		composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
		cfg, err := config.LoadConfig()
		if err != nil {
			t.Fatalf("load the configuration: %v", err)
		}

		application, err := New(context.Background(), cfg)
		if err != nil {
			t.Fatalf("app.New refused a correctly configured deployment: %v. The "+
				"negative case above would then prove nothing", err)
		}
		if application == nil {
			t.Fatal("app.New returned no error and no App")
		}
		t.Cleanup(func() { _ = application.Scheduler.Shutdown() })

		// And the step main.go takes next actually works, which is what makes
		// "before tasks start" a meaningful boundary rather than a phrase.
		if err := application.StartTasks(); err != nil {
			t.Fatalf("StartTasks failed on a composed application: %v", err)
		}
		jobs := application.Scheduler.Jobs()
		if len(jobs) == 0 {
			t.Fatal("StartTasks registered no jobs, so the negative case's " +
				"refusal is not being compared against a deployment that would " +
				"otherwise have scheduled work")
		}
	})
}

// compositionTestAPIKeys is one key set of one key, shaped exactly as
// API_AUTH_KEYS_JSON is in production. The secret is generated per run and never
// leaves this process, so nothing here is a credential that could reach an
// artifact.
func compositionTestAPIKeys() string {
	secret := "composition-root-test-secret-" + uuid.NewString()
	digest := sha256.Sum256([]byte(secret))
	return fmt.Sprintf(
		`[{"id":"composition-test","project_id":%q,"sha256":%q,"scopes":["ledger:read"]}]`,
		uuid.New(), hex.EncodeToString(digest[:]))
}

// compositionTestCursorKey is a fresh 32-byte secret per run, encoded the way
// API_CURSOR_HMAC_KEY requires. Generated rather than hardcoded so no fixed
// secret exists anywhere in the tree.
func compositionTestCursorKey(t *testing.T) string {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("generate a cursor key: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(key)
}

// compositionNodeTip is the height the stub node reports. It only has to be far
// enough above the bootstrap anchor that provisioning has somewhere to start.
const compositionNodeTip = 2000

// compositionBlockHash derives a per-height hash so getblockhash and getblock
// agree without the fixture holding a table. Genesis is the one value that
// matters, and it is the parameter this test varies.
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
