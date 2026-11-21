package chains

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"
)

// One mainnet rule for every node, index and explorer URL, on every path that dials it: plain http only to a
// literal loopback or private address, and never with a key in the query. EVM nodes and Tronscan had it; Bitcoin,
// its Esplora index, XRPL, Solana and ETHERSCAN_BASE_URL did not (round 29, R29N-PLAINTEXT).
func TestMainnetHoldsEveryNodeURLToOneTransportRule(t *testing.T) {
	const (
		public  = "http://rpc.example.com:8080/path-secret"
		private = "http://10.0.3.9:8332/path-secret"
		queried = "http://127.0.0.1:8899/?api-key=query-secret"
	)
	paths := map[string]func(mode config.Mode, url string) error{
		"BITCOIN_NODE_URL": func(mode config.Mode, url string) error {
			chain := &bitcoinChain{cfg: bitcoinConfig{Mode: mode, NodeUrl: url,
				HistoryIndexURL: "https://esplora.example.com/api"}}
			chain.cfg.Canonical.Enabled = true
			return chain.Provision(context.Background())
		},
		"BITCOIN_HISTORY_INDEX_URL": func(mode config.Mode, url string) error {
			chain := &bitcoinChain{cfg: bitcoinConfig{Mode: mode, HistoryIndexURL: url}}
			chain.cfg.Canonical.Enabled = true
			return chain.Provision(context.Background())
		},
		"XRPL_NODE_URL": func(mode config.Mode, url string) (err error) {
			// Past the gate, Init needs a database this test has none of.
			defer func() {
				if recovered := recover(); recovered != nil {
					err = fmt.Errorf("Init ran past the gate: %v", recovered)
				}
			}()
			chain := &xrplChain{cfg: xrplConfig{NodeUrl: url, Mnemonic: mainnetTestMnemonic}}
			_, err = chain.Init(Deps{Mode: mode})
			return err
		},
		"SOLANA_NODE_URL": func(mode config.Mode, url string) error {
			chain := &solanaChain{cfg: solanaConfig{Mode: mode, NodeUrl: url}}
			chain.cfg.Canonical.Enabled = true
			return chain.Provision(context.Background())
		},
		// The CLI's token reader dials the same node.
		"SOLANA_NODE_URL (CLI)": func(mode config.Mode, url string) error {
			t.Setenv("SOLANA_NODE_URL", url)
			_, _, err := TokenReaders(mode)(context.Background(), solanaID(mode))
			return err
		},
	}
	for name, dial := range paths {
		setting := strings.TrimSuffix(name, " (CLI)")
		// Admitted ones run on into the composition, which needs a database: their gate answers alone.
		if err := nodeURLGate(config.ModeMainnet, setting, private); err != nil {
			t.Fatalf("%s: mainnet refused plain http to a private address: %v", name, err)
		}
		for _, url := range []string{public, queried} {
			err := dial(config.ModeMainnet, url)
			if err == nil || !strings.Contains(err.Error(), "mainnet "+setting+" must be an https:// URL") ||
				strings.Contains(err.Error(), "-secret") {
				t.Fatalf("%s=%s on mainnet: %v, want the setting refused by name, never its URL", name, url, err)
			}
			if err := nodeURLGate(config.ModeTestnet, setting, url); err != nil {
				t.Fatalf("%s=%s on testnet: %v, want it admitted", name, url, err)
			}
		}
	}
}

// The client puts ETHERSCAN_API_KEY in every request's query, so mainnet takes https alone, whatever the host.
func TestMainnetEtherscanTakesHTTPSAlone(t *testing.T) {
	for url, admitted := range map[string]bool{
		"https://api.etherscan.io/v2/api": true, "http://127.0.0.1:8080/v2/api": false,
		"http://api.etherscan.io/v2/api": false,
	} {
		chain := &evmChain{cfg: evmConfig{Mode: config.ModeMainnet, EtherscanBaseURL: url, EtherscanAPIKey: "key"},
			builtinChainIDs: map[int64]bool{1: true}}
		_, err := chain.canonicalEtherscanClient(1)
		// Named for the query, never sent to a private address that would be refused next.
		if (err == nil) != admitted || (err != nil && (!strings.Contains(err.Error(), "ETHERSCAN_BASE_URL") ||
			!strings.Contains(err.Error(), "key in its query"))) {
			t.Fatalf("mainnet ETHERSCAN_BASE_URL=%s: %v, want admitted %t", url, err, admitted)
		}
		chain.cfg.Mode = config.ModeTestnet
		if _, err := chain.canonicalEtherscanClient(1); err != nil {
			t.Fatalf("testnet ETHERSCAN_BASE_URL=%s: %v", url, err)
		}
	}
}

func solanaID(mode config.Mode) uuid.UUID {
	if mode == config.ModeMainnet {
		return constants.GetSolanaBlockchainID(models.SolanaMainnet)
	}
	return constants.GetSolanaBlockchainID(models.SolanaDevnet)
}
