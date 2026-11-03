package main

import (
	"strings"
	"testing"

	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// The binary hands reanchor the nodes its environment names; without that wiring every run is refused unread.
func TestTheBinaryOpensTheNodesReanchorReads(t *testing.T) {
	admin := testutil.NewPostgresDB(t)
	sepolia := constants.GetEthereumBlockchainID(models.EthereumTestnetSepolia)
	output, err := runFiatless(t, []string{runtimeDSN(t, admin), "MODE=testnet", "API_AUTH_KEYS_JSON=" + apiKeys()}, "",
		"reanchor", "-chain", sepolia.String(), "-anchor", "90", "-archive", "https://archive.example",
		"-operator", "alice", "-reason", "receipts pruned past the outage")
	if err == nil || !strings.Contains(output, "has no live:evm:canonical:v1 checkpoint") {
		t.Fatalf("reanchor exited %v, want the missing checkpoint named:\n%s", err, output)
	}
}
