package chains

import (
	"context"
	"strings"
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/testutil"

	"github.com/sethvargo/go-envconfig"
)

// L30-07: on mainnet an unset SOLANA_NODE_URL fell back to Solana's public endpoint, which the trust model says never
// to use. A mainnet Solana seed with the setting unset now leaves Solana out naming it, before any node is asked;
// devnet still falls back to its public endpoint.
func TestAnUnsetSolanaNodeURLLeavesMainnetSolanaOutByName(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	mainnet := loadSolanaChain(t, db, "", nil, config.ModeMainnet)
	if got := mainnet.nodeURL(); got != "" {
		t.Fatalf("mainnet Solana with SOLANA_NODE_URL unset reads %s", got)
	}
	err := mainnet.Provision(context.Background())
	if err == nil || !strings.Contains(err.Error(), "SOLANA_NODE_URL") || mainnet.bundle != nil {
		t.Fatalf("mainnet Solana with SOLANA_NODE_URL unset = %v, want it left out naming the setting", err)
	}
	if got := loadSolanaChain(t, db, "", nil, config.ModeTestnet).nodeURL(); got != "https://api.devnet.solana.com" {
		t.Fatalf("devnet Solana with SOLANA_NODE_URL unset reads %q, want the public devnet endpoint", got)
	}
}

// R30F-SOL-PACE: the pace budget test (chainsync/solana/runtime) runs at this default under a cap of 6 getBlock a
// second; at 10, or at 6 itself, the scanner never caught up.
func TestSolanaRPSDefaultsJustUnderTheCommonGetBlockCap(t *testing.T) {
	t.Parallel()
	var shipped solanaConfig
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: &shipped, Lookuper: envconfig.MapLookuper(map[string]string{}),
	}); err != nil {
		t.Fatal(err)
	}
	if shipped.RPS != 5.8 {
		t.Fatalf("SOLANA_RPS defaults to %v, want 5.8, the rate the pace test measures", shipped.RPS)
	}
}
