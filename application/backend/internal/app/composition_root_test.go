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
	// Bitcoin is the only chain configured. Every other chain reports
	// enabled=false without a mnemonic, so this keeps the test about one lane.
	t.Setenv("BITCOIN_WALLET_MNEMONIC",
		"abandon abandon abandon abandon abandon abandon "+
			"abandon abandon abandon abandon abandon about")
	t.Setenv("BITCOIN_NODE_URL", nodeURL)
	t.Setenv("BITCOIN_CANONICAL_ENABLED", "true")
}

// TestAMisconfiguredChainIsInertAndTheProcessSurvivesIt is the composition
// root's safety unit (R0), restated 2026-09-22.
//
// It used to assert the opposite: a Bitcoin node serving another network's
// genesis made app.New return an error and a nil App, so main.go's log.Fatalf
// ran and nothing started. That is the stronger-sounding guarantee and it was
// measured to be the more dangerous one. On 2026-09-22 three unrelated
// provisioning failures inside one hour -- a Solana provider's monthly cap, a
// four-day-old image against a current override, and an EVM sweep policy naming
// a token not yet admitted -- each killed the whole backend. The first had been
// crash-looping 1,919 times and had frozen four healthy chains for three days,
// while their own nodes were fine.
//
// The guarantee that actually matters is not that the process dies. It is that
// the misconfigured chain cannot move money. Both halves below prove exactly
// that, and the process stays up either way, because the lanes that DID compose
// are still settling other people's money.
func TestAMisconfiguredChainIsInertAndTheProcessSurvivesIt(t *testing.T) {
	// Bitcoin signet's real truncated genesis, which is what a testnet
	// deployment's CAIP-2 reference is.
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

		// The whole safety argument. a.Chains is what the task collector, the
		// router, readiness and the public API store all read, so a chain absent
		// from it schedules no work and POST /wallets will not hand out an
		// address on it. Bitcoin was the ONLY configured chain here, so an empty
		// list is the complete statement.
		if len(application.Chains) != 0 {
			t.Fatalf("a chain whose node serves another network composed anyway: %d "+
				"chains are live", len(application.Chains))
		}

		// Absent is indistinguishable from never-configured, and a lane that is
		// silently not running is this system's worst failure shape. The failure
		// has to be recorded and it has to name the reason an operator acts on.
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

		// And the step main.go takes next must still work, or "the process
		// survives it" is a phrase rather than a property.
		if err := application.StartTasks(); err != nil {
			t.Fatalf("StartTasks failed after a chain did not compose: %v", err)
		}
	})

	// The positive control. Without it the case above would pass if app.New
	// composed NOTHING — including a correct configuration — which is a dead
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
		`[{"id":"composition-test","sha256":%q,"scopes":["ledger:read"]}]`,
		hex.EncodeToString(digest[:]))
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

// refusingSolanaNode answers every Solana RPC the way a provider over its
// monthly allowance does. getGenesisHash is the first call canonical
// provisioning makes, so this is where the chain stops.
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

// TestOneChainsProviderDoesNotStopTheOthers is the scenario, reproduced.
//
// On 2026-09-22 a Solana provider's monthly cap was reached at 00:50. By 05:20
// Bitcoin, Ethereum, Tron and XRPL had all stopped ingesting -- not because
// anything was wrong with them, but because the Solana provisioning error
// reached main.go's log.Fatalf and Docker restarted the process, 1,919 times
// over three days.
//
// The chain that fails here is the one that failed there, refused by the same
// error its provider returned. What must NOT happen is the healthy chain going
// with it.
func TestOneChainsProviderDoesNotStopTheOthers(t *testing.T) {
	const signetGenesis = "00000008819873e925422c1ff0f99f7c"
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))

	// A second chain, configured exactly as a deployment configures it, whose
	// provider is over its allowance.
	t.Setenv("SOLANA_WALLET_MNEMONIC",
		"abandon abandon abandon abandon abandon abandon "+
			"abandon abandon abandon abandon abandon about")
	t.Setenv("SOLANA_NODE_URL", refusingSolanaNode(t))
	t.Setenv("SOLANA_CANONICAL_ENABLED", "true")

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

	// The healthy chain is not merely listed: its work is scheduled.
	if err := application.StartTasks(); err != nil {
		t.Fatalf("StartTasks failed while one chain was degraded: %v", err)
	}
	if len(application.Scheduler.Jobs()) == 0 {
		t.Fatal("no job was scheduled, so 'the others keep running' is unproven")
	}
}
