package app_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/app"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/server"
)

// The restore drill's risk: a database scanned before, started by a process that lost the settings that ran it.
func TestReadinessNamesEachNetworkTheDatabaseScannedThatThisStartDoesNotRun(t *testing.T) {
	bitcoin := "Bitcoin SIGNET (" + chainids.GetBitcoinBlockchainID(models.BitcoinSignet).String() + ")"
	sepolia := "Ethereum SEPOLIA (" + chainids.GetEthereumBlockchainID(models.EthereumTestnetSepolia).String() + ")"
	added := chainids.DeriveBlockchainID(fmt.Sprintf("evm-%d", app.HealthyEVMChainID)).String()

	t.Run("a restart with every setting it had is not degraded by them", func(t *testing.T) {
		boot := app.StartedOnceWithThreeNetworks(t)
		code, chains := readinessChains(t, boot())
		if code != http.StatusOK || chains.Status != "ok" {
			t.Fatalf("/readyz = %d, chains %s %q: the networks it runs are named", code, chains.Status, chains.Detail)
		}
	})

	t.Run("a start that lost every secret names each network it no longer watches", func(t *testing.T) {
		boot := app.StartedOnceWithThreeNetworks(t)
		for _, name := range []string{"BITCOIN_WALLET_MNEMONIC", "ETHEREUM_WALLET_MNEMONIC"} {
			t.Setenv(name, "")
		}
		application := boot()
		if len(application.Chains) != 0 {
			t.Fatalf("composed %d chains, want none", len(application.Chains))
		}
		code, chains := readinessChains(t, application)
		unwatched := unwatchedNetworks(t, code, chains)
		if !strings.Contains(unwatched, bitcoin) || !strings.Contains(unwatched, sepolia) {
			t.Fatalf("the chains check %q does not name %s and %s", chains.Detail, bitcoin, sepolia)
		}
		// The added network's own setting is still there, so it is left out and named with that reason.
		if strings.Contains(unwatched, added) ||
			!strings.Contains(chains.Detail, "network eip155:80002: EVM_80002_NODE_URL needs ETHEREUM_WALLET_MNEMONIC") {
			t.Fatalf("the added network is not reported as left out alone: %q", chains.Detail)
		}
	})

	t.Run("a start without one network's settings names that network alone", func(t *testing.T) {
		for setting, want := range map[string]string{"ETHEREUM_NODE_URL": sepolia, "EVM_80002_NODE_URL": "EVM-80002 EVM (" + added + ")"} {
			boot := app.StartedOnceWithThreeNetworks(t)
			// Setenv restores it; Unsetenv is what a removed line is.
			t.Setenv(setting, "")
			if err := os.Unsetenv(setting); err != nil {
				t.Fatal(err)
			}
			code, chains := readinessChains(t, boot())
			if unwatched := unwatchedNetworks(t, code, chains); unwatched != want {
				t.Fatalf("without %s named %q, want only %s", setting, unwatched, want)
			}
		}
	})

	t.Run("a network left out is reported as before, not as unwatched", func(t *testing.T) {
		boot := app.StartedOnceWithThreeNetworks(t)
		t.Setenv("BITCOIN_WALLET_ADDRESS_TYPE", "bech32")
		t.Setenv("ETHEREUM_NODE_URL", "ftp://node.invalid")
		code, chains := readinessChains(t, boot())
		if code != http.StatusServiceUnavailable || chains.Status != "failed" {
			t.Fatalf("/readyz = %d, chains %s, want 503 failed", code, chains.Status)
		}
		for _, want := range []string{
			"configured but not composed", "Bitcoin: initialize: invalid bitcoin address type",
			"network eip155:11155111", "ETHEREUM_NODE_URL: create ethereum rpc client",
		} {
			if !strings.Contains(chains.Detail, want) {
				t.Fatalf("the chains check %q does not say %q", chains.Detail, want)
			}
		}
		if strings.Contains(chains.Detail, "not being watched") {
			t.Fatalf("a network left out is named as unwatched too: %q", chains.Detail)
		}
	})
}

type readinessCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

func readinessChains(t *testing.T, application *app.App) (int, readinessCheck) {
	t.Helper()
	response := httptest.NewRecorder()
	server.NewRouter(application).ServeHTTP(response, readyz(app.ReadinessAPIKey))
	var report struct {
		Checks []readinessCheck `json:"checks"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode /readyz: %v", err)
	}
	var chains readinessCheck
	for _, check := range report.Checks {
		if check.Status == "failed" && check.Name != "chains" {
			t.Fatalf("check %s failed too (%s): the chains check is not what degrades", check.Name, check.Detail)
		}
		if check.Name == "chains" {
			chains = check
		}
	}
	return response.Code, chains
}

// The networks the chains check names as unwatched, or a failure when it names none.
func unwatchedNetworks(t *testing.T, code int, chains readinessCheck) string {
	t.Helper()
	if code != http.StatusServiceUnavailable || chains.Status != "failed" {
		t.Fatalf("/readyz = %d, chains %s %q, want 503 failed", code, chains.Status, chains.Detail)
	}
	_, named, found := strings.Cut(chains.Detail, "so their deposits are not being watched -- ")
	named, next, _ := strings.Cut(named, "; configure each")
	if !found || !strings.Contains(next, "or retire it -- see https://fiatless.devforth.io/operate/install/deploy#") {
		t.Fatalf("the chains check %q names no unwatched network with its next step", chains.Detail)
	}
	return named
}
