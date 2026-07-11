package chains

import (
	"testing"

	"fiatless/internal/config"
)

// These endpoints have no static env default because the correct public host
// depends on MODE; the resolvers must pick the right network and always honor
// an explicit override.

func TestTronNodeAddressByMode(t *testing.T) {
	cases := []struct {
		name     string
		cfg      tronConfig
		expected string
	}{
		{"mainnet default", tronConfig{Mode: config.ModeMainnet}, "grpc.trongrid.io:50051"},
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

func TestSolanaNodeURLByMode(t *testing.T) {
	cases := []struct {
		name     string
		cfg      solanaConfig
		expected string
	}{
		{"mainnet default", solanaConfig{Mode: config.ModeMainnet}, "https://api.mainnet-beta.solana.com"},
		{"testnet default", solanaConfig{Mode: config.ModeTestnet}, "https://api.devnet.solana.com"},
		{"override wins on mainnet", solanaConfig{Mode: config.ModeMainnet, NodeUrl: "http://localhost:8899"}, "http://localhost:8899"},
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
