package chains

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/config"
)

func TestTronNodeAddressByMode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		cfg      tronConfig
		expected string
	}{
		{"mainnet default", tronConfig{Mode: config.ModeMainnet}, "grpc.trongrid.io:443"},
		{"testnet default", tronConfig{Mode: config.ModeTestnet}, "grpc.nile.trongrid.io:50051"},
		{"empty mode is testnet", tronConfig{}, "grpc.nile.trongrid.io:50051"},
		{"override wins on mainnet", tronConfig{Mode: config.ModeMainnet, NodeAddress: "my-node:50051"}, "my-node:50051"},
		{"override wins on testnet", tronConfig{Mode: config.ModeTestnet, NodeAddress: "my-node:50051"}, "my-node:50051"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &tronChain{cfg: tc.cfg}
			if got := c.nodeAddress(); got != tc.expected {
				t.Fatalf("nodeAddress() = %q, want %q", got, tc.expected)
			}
		})
	}
}

func TestTronscanBaseURLByMode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		cfg      tronConfig
		expected string
	}{
		{"mainnet default", tronConfig{Mode: config.ModeMainnet}, "https://apilist.tronscanapi.com"},
		{"testnet default", tronConfig{Mode: config.ModeTestnet}, "https://nileapi.tronscan.org"},
		{"override wins", tronConfig{Mode: config.ModeTestnet, TronscanBaseURL: "http://localhost:9000"}, "http://localhost:9000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &tronChain{cfg: tc.cfg}
			if got := c.tronscanBaseURL(); got != tc.expected {
				t.Fatalf("tronscanBaseURL() = %q, want %q", got, tc.expected)
			}
		})
	}
}

func TestSolanaNodeURLHasNoDefault(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		cfg      solanaConfig
		expected string
	}{
		{"mainnet has none", solanaConfig{Mode: config.ModeMainnet}, ""},
		{"testnet has none", solanaConfig{Mode: config.ModeTestnet}, ""},
		{"override wins on mainnet", solanaConfig{Mode: config.ModeMainnet, NodeUrl: "http://localhost:8899"}, "http://localhost:8899"},
		{"override wins on testnet", solanaConfig{Mode: config.ModeTestnet, NodeUrl: "http://localhost:8899"}, "http://localhost:8899"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &solanaChain{cfg: tc.cfg}
			if got := c.nodeURL(); got != tc.expected {
				t.Fatalf("nodeURL() = %q, want %q", got, tc.expected)
			}
		})
	}
}
