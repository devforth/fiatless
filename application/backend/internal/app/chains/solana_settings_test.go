package chains

import (
	"context"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/sethvargo/go-envconfig"
)

// L30-07: an unset SOLANA_NODE_URL fell back to Solana's public endpoint, which the trust model says never to use
// and which answers a scanner 429. A Solana seed with the setting unset leaves Solana out naming it, on every network,
// before any node is asked.
func TestAnUnsetSolanaNodeURLLeavesSolanaOutByName(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	for _, mode := range []config.Mode{config.ModeMainnet, config.ModeTestnet} {
		chain := loadSolanaChain(t, db, "", nil, mode)
		if got := chain.nodeURL(); got != "" {
			t.Fatalf("%s Solana with SOLANA_NODE_URL unset reads %s", mode, got)
		}
		err := chain.Provision(context.Background())
		if err == nil || !strings.Contains(err.Error(), "SOLANA_NODE_URL") || chain.bundle != nil {
			t.Fatalf("%s Solana with SOLANA_NODE_URL unset = %v, want it left out naming the setting", mode, err)
		}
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
