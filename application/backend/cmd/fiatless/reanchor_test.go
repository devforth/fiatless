package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The binary hands reanchor the nodes its environment names; without that wiring every run is refused unread.
func TestTheBinaryOpensTheNodesReanchorReads(t *testing.T) {
	admin := testutil.NewPostgresDB(t)
	sepolia := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	output, err := runFiatless(t, []string{runtimeDSN(t, admin), "MODE=testnet", "API_AUTH_KEYS_JSON=" + apiKeys()}, "",
		"reanchor", "-network", sepolia.String(), "-anchor", "90", "-archive", "https://archive.example",
		"-operator", "alice", "-reason", "receipts pruned past the outage")
	if err == nil || !strings.Contains(output, "has no live:evm:canonical:v1 checkpoint") {
		t.Fatalf("reanchor exited %v, want the missing checkpoint named:\n%s", err, output)
	}
}

// The process list shows every argument (Codex A-07): a door's node URL and its key may come from a file instead.
func TestTheDoorsReadTheirNodeURLFromAFileWhenTheFlagIsLeftOut(t *testing.T) {
	admin := testutil.NewPostgresDB(t)
	sepolia := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia).String()
	// The Tron check asks its node first; the node's own refusal ends it at once.
	tron := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"Error":"r30-refusal-from-the-node"}`)
	}))
	defer tron.Close()
	base := []string{runtimeDSN(t, admin), "MODE=testnet", "API_AUTH_KEYS_JSON=" + apiKeys()}
	for _, door := range []struct {
		setting, url, past string
		args               []string
	}{
		{"FIATLESS_ARCHIVE_URL", "https://archive.example", "has no live:evm:canonical:v1 checkpoint",
			[]string{"reanchor", "-network", sepolia, "-anchor", "90", "-operator", "alice", "-reason",
				"receipts pruned past the outage"}},
		{"FIATLESS_ARCHIVE_URL", "https://archive.example", "has no live:evm:canonical:v1 checkpoint",
			[]string{"evm-untraceable-pass", "-network", sepolia, "-operator", "alice", "-reason",
				"the block's trace outlasts the node"}},
		{"FIATLESS_TRON_TRACE_NODE_URL", tron.URL, "r30-refusal-from-the-node", []string{"tron-unreadable-check",
			"-tx", strings.Repeat("ab", 32), "-block", strings.Repeat("cd", 32)}},
	} {
		file := filepath.Join(t.TempDir(), "node_url")
		if err := os.WriteFile(file, []byte(door.url+"/v1/secret-provider-key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		output, err := runFiatless(t, append(base, door.setting+"_FILE="+file), "", door.args...)
		if err == nil || !strings.Contains(output, door.past) || strings.Contains(output, "secret-provider-key") {
			t.Fatalf("%s with the URL in a file exited %v, want it past the URL to %q:\n%s", door.args[0], err,
				door.past, output)
		}
		output, err = runFiatless(t, base, "", door.args...)
		if err == nil || !strings.Contains(output, door.setting+" or its _FILE") {
			t.Fatalf("%s with no URL exited %v, want both ways to give it named:\n%s", door.args[0], err, output)
		}
	}
}
