package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	evmprovisioning "fiatless/internal/chainsync/evm/provisioning"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// One run of the binary as an operator starts it; a server run is stopped once until is in its output.
func runFiatless(t *testing.T, env []string, until string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], args...)
	// Every network needs a webhook key; a test without one sends it empty, as exec keeps a name's last value.
	child.Env = append([]string{childEnv + "=1", "PATH=" + os.Getenv("PATH"),
		"WEBHOOK_SIGNING_KEY=" + strings.Repeat("A", 43)}, env...)
	output := &lockedBuffer{}
	child.Stdout, child.Stderr = output, output
	if err := child.Start(); err != nil {
		t.Fatalf("start the process: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- child.Wait() }()
	for {
		select {
		case err := <-exited:
			return output.String(), err
		case <-time.After(20 * time.Millisecond):
		}
		if until != "" && strings.Contains(output.String(), until) {
			_ = child.Process.Kill()
			<-exited
			return output.String(), nil
		}
	}
}

func runtimeDSN(t *testing.T, admin *gorm.DB) string {
	t.Helper()
	return "DATABASE_DSN=" + testutil.PostgresVerifiedRoleDSN(t, admin, testutil.PostgresRuntimeRole)
}

// A BSC node whose every address holds a token answering decimals() with 18, as BSC USDT does.
func bscTokenNode(t *testing.T, chainID int64) string {
	t.Helper()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		result := `"0x"`
		switch request.Method {
		case "eth_chainId":
			result = fmt.Sprintf(`"0x%x"`, chainID)
		case "eth_getCode":
			result = `"0x6080"`
		case "eth_call":
			if len(request.Params) > 0 && strings.Contains(string(request.Params[0]), `"0x313ce567"`) {
				result = fmt.Sprintf(`"0x%064x"`, 18)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, request.ID, result)
	}))
	t.Cleanup(node.Close)
	return node.URL
}

// Mainnet's only listing path, end to end: the node is read through the operator's environment.
func TestTheCLIListsATokenOnlyWithTheDecimalsItsNodeReports(t *testing.T) {
	admin := testutil.NewPostgresDB(t)
	if err := constants.InitDatabaseData(context.Background(), repositories.NewRepositories(admin)); err != nil {
		t.Fatalf("seed the built-in networks: %v", err)
	}
	bsc := constants.GetBSCBlockchainID(models.BSCTestnet)
	if err := evmprovisioning.SeedEVMCanonical(context.Background(), admin, []evmprovisioning.Network{{
		BlockchainID: bsc, ChainID: 97, NativeDecimals: 18, RequiredConfirmations: 12,
	}}, "cli-listing-test"); err != nil {
		t.Fatalf("provision BSC testnet: %v", err)
	}
	dsn := runtimeDSN(t, admin)
	admit := func(node, decimals string) (string, error) {
		return runFiatless(t, []string{dsn, "MODE=testnet", "API_AUTH_KEYS_JSON=" + apiKeys(), "BSC_NODE_URL=" + node},
			"", "admit-asset", "-network", bsc.String(), "-standard", "evm_erc20",
			"-contract", "0x337610d27c682e347c9cd60bd4b3b107c9d34ddd", "-decimals", decimals, "-coin", "usdt",
			"-operator", "operator:cli", "-reason", "pilot lists BSC USDT")
	}
	revisions := func() (count int64) {
		if err := admin.Raw(`SELECT count(*) FROM asset_allowlist_revisions WHERE blockchain_id = ?`, bsc).
			Scan(&count).Error; err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := revisions()

	for name, run := range map[string]struct{ node, decimals, refusal string }{
		"the 6 a listing site shows": {bscTokenNode(t, 97), "6",
			"the contract reports 18 decimals, the request says 6"},
		"a node on BSC mainnet": {bscTokenNode(t, 56), "18",
			"BSC_NODE_URL: EVM RPC chain ID 56 differs from configured 97"},
	} {
		output, err := admit(run.node, run.decimals)
		if err == nil || !strings.Contains(output, "nothing was listed") || !strings.Contains(output, run.refusal) {
			t.Fatalf("%s: exit %v, want a refusal naming %q:\n%s", name, err, run.refusal, output)
		}
		if got := revisions(); got != before {
			t.Fatalf("%s: a refused listing published (%d -> %d revisions)", name, before, got)
		}
	}

	output, err := admit(bscTokenNode(t, 97), "18")
	if err != nil || !strings.Contains(output, "admitted asset") || revisions() != before+1 {
		t.Fatalf("the contract's own 18 decimals: exit %v, %d revisions:\n%s", err, revisions(), output)
	}
}
