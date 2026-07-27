package chains

import (
	"context"
	"reflect"
	"sort"
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
)

func TestRootModeOverridesEnvironmentAcrossEveryChain(t *testing.T) {
	tests := []struct {
		name     string
		envMode  string
		rootMode config.Mode
	}{
		{name: "root mainnet overrides testnet environment", envMode: "testnet", rootMode: config.ModeMainnet},
		{name: "root testnet overrides mainnet environment", envMode: "mainnet", rootMode: config.ModeTestnet},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("MODE", test.envMode)
			configured := All()
			for _, chain := range configured {
				if err := envconfig.Process(context.Background(), chain.Config()); err != nil {
					t.Fatalf("process %s config: %v", chain.Name(), err)
				}
				if err := chain.ApplyProcessMode(test.rootMode); err != nil {
					t.Fatalf("apply %s root mode: %v", chain.Name(), err)
				}
				assertChainMode(t, chain, test.rootMode)
			}

			got := ConfiguredBlockchainIDs(configured)
			want := expectedConfiguredBlockchainIDs(test.rootMode)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("configured blockchain IDs = %v, want %v", got, want)
			}

			// Registration order and custody enablement do not define the token
			// catalog. All test configs are credential-free, and reversing their
			// order must produce exactly the same sorted set.
			for left, right := 0, len(configured)-1; left < right; left, right = left+1, right-1 {
				configured[left], configured[right] = configured[right], configured[left]
			}
			if reversed := ConfiguredBlockchainIDs(configured); !reflect.DeepEqual(reversed, want) {
				t.Fatalf("reversed configured blockchain IDs = %v, want stable %v", reversed, want)
			}
		})
	}
}

func TestDisabledChainsDefensivelyApplyInjectedModeDuringInit(t *testing.T) {
	tests := []struct {
		name  string
		chain Chain
	}{
		{name: "Tron", chain: &tronChain{cfg: tronConfig{Mode: config.ModeTestnet}}},
		{name: "Solana", chain: &solanaChain{cfg: solanaConfig{Mode: config.ModeTestnet}}},
		{name: "XRPL", chain: &xrplChain{cfg: xrplConfig{Mode: config.ModeTestnet}}},
		{name: "Bitcoin", chain: &bitcoinChain{cfg: bitcoinConfig{Mode: config.ModeTestnet}}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			enabled, err := test.chain.Init(Deps{Mode: config.ModeMainnet})
			if err != nil {
				t.Fatalf("Init disabled %s: %v", test.name, err)
			}
			if enabled {
				t.Fatalf("credential-free %s chain unexpectedly enabled", test.name)
			}
			assertChainMode(t, test.chain, config.ModeMainnet)
		})
	}
}

func TestApplyProcessModeRejectsUnknownModeWithoutMutation(t *testing.T) {
	chain := &tronChain{cfg: tronConfig{Mode: config.ModeMainnet}}
	if err := chain.ApplyProcessMode(config.Mode("staging")); err == nil {
		t.Fatal("unknown root mode was accepted")
	}
	if chain.cfg.Mode != config.ModeMainnet {
		t.Fatalf("mode mutated after rejected value: got %q, want %q", chain.cfg.Mode, config.ModeMainnet)
	}
}

func assertChainMode(t *testing.T, chain Chain, mode config.Mode) {
	t.Helper()
	switch chain := chain.(type) {
	case *evmChain:
		if chain.cfg.Mode != mode {
			t.Fatalf("EVM mode = %q, want %q", chain.cfg.Mode, mode)
		}
		if mode == config.ModeMainnet && (chain.ethNetwork() != models.EthereumMainnet || chain.bscNetwork() != models.BSCMainnet) {
			t.Fatalf("EVM resolved non-mainnet networks in mainnet mode: %q/%q", chain.ethNetwork(), chain.bscNetwork())
		}
		if mode == config.ModeTestnet && (chain.ethNetwork() != models.EthereumTestnetSepolia || chain.bscNetwork() != models.BSCTestnet) {
			t.Fatalf("EVM resolved non-testnet networks in testnet mode: %q/%q", chain.ethNetwork(), chain.bscNetwork())
		}
	case *tronChain:
		if chain.cfg.Mode != mode {
			t.Fatalf("Tron mode = %q, want %q", chain.cfg.Mode, mode)
		}
		if mode == config.ModeMainnet && (chain.network() != models.TronMainnet || chain.nodeAddress() != "grpc.trongrid.io:50051" || chain.tronscanBaseURL() != "https://apilist.tronscanapi.com") {
			t.Fatalf("Tron mainnet defaults = %q/%q/%q", chain.network(), chain.nodeAddress(), chain.tronscanBaseURL())
		}
		if mode == config.ModeTestnet && (chain.network() != models.TronTestnetNile || chain.nodeAddress() != "grpc.nile.trongrid.io:50051" || chain.tronscanBaseURL() != "https://nileapi.tronscan.org") {
			t.Fatalf("Tron testnet defaults = %q/%q/%q", chain.network(), chain.nodeAddress(), chain.tronscanBaseURL())
		}
	case *solanaChain:
		if chain.cfg.Mode != mode {
			t.Fatalf("Solana mode = %q, want %q", chain.cfg.Mode, mode)
		}
		if mode == config.ModeMainnet && (chain.network() != models.SolanaMainnet || chain.nodeURL() != "https://api.mainnet-beta.solana.com") {
			t.Fatalf("Solana mainnet defaults = %q/%q", chain.network(), chain.nodeURL())
		}
		if mode == config.ModeTestnet && (chain.network() != models.SolanaDevnet || chain.nodeURL() != "https://api.devnet.solana.com") {
			t.Fatalf("Solana testnet defaults = %q/%q", chain.network(), chain.nodeURL())
		}
	case *xrplChain:
		if chain.cfg.Mode != mode {
			t.Fatalf("XRPL mode = %q, want %q", chain.cfg.Mode, mode)
		}
		if mode == config.ModeMainnet && chain.network() != models.XRPLMainnet {
			t.Fatalf("XRPL network = %q, want mainnet", chain.network())
		}
		if mode == config.ModeTestnet && chain.network() != models.XRPLTestnet {
			t.Fatalf("XRPL network = %q, want testnet", chain.network())
		}
	case *bitcoinChain:
		if chain.cfg.Mode != mode {
			t.Fatalf("Bitcoin mode = %q, want %q", chain.cfg.Mode, mode)
		}
		if mode == config.ModeMainnet && chain.network() != models.BitcoinMainnet {
			t.Fatalf("Bitcoin network = %q, want mainnet", chain.network())
		}
		if mode == config.ModeTestnet && chain.network() != models.BitcoinSignet {
			t.Fatalf("Bitcoin network = %q, want signet", chain.network())
		}
	default:
		t.Fatalf("unexpected chain type %T", chain)
	}
}

func expectedConfiguredBlockchainIDs(mode config.Mode) []uuid.UUID {
	ethNetwork, bscNetwork := models.EthereumTestnetSepolia, models.BSCTestnet
	tronNetwork, solanaNetwork := models.TronTestnetNile, models.SolanaDevnet
	xrplNetwork, bitcoinNetwork := models.XRPLTestnet, models.BitcoinSignet
	if mode == config.ModeMainnet {
		ethNetwork, bscNetwork = models.EthereumMainnet, models.BSCMainnet
		tronNetwork, solanaNetwork = models.TronMainnet, models.SolanaMainnet
		xrplNetwork, bitcoinNetwork = models.XRPLMainnet, models.BitcoinMainnet
	}

	ids := []uuid.UUID{
		constants.GetEthereumBlockchainID(ethNetwork),
		constants.GetBSCBlockchainID(bscNetwork),
		constants.GetTronBlockchainID(tronNetwork),
		constants.GetSolanaBlockchainID(solanaNetwork),
		constants.GetXRPLBlockchainID(xrplNetwork),
		constants.GetBitcoinBlockchainID(bitcoinNetwork),
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	return ids
}
