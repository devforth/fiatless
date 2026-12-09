package chains

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinoutbound"
	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// What the network page and the merchant API read from the composed lane: Sweep now for this network only,
// BITCOIN_SWEEP_MINIMUM_SAT in BTC, and no sweep advertised once a scheduled open has read the switch off.
func TestTheComposedBitcoinLaneOpensNowShowsItsMinimumAndHonoursTheSwitch(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
	chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, map[string]string{
		"BITCOIN_OUTBOUND_ENABLED": "true", "BITCOIN_SWEEP_MINIMUM_SAT": "150000",
	})
	ctx := context.Background()
	if err := chain.Provision(ctx); err != nil {
		t.Fatalf("provision testnet Bitcoin: %v", err)
	}
	if chain.sweepWorker == nil {
		t.Fatal("Bitcoin composed no consolidation lane, so this proves nothing")
	}
	networkID := chain.sweepNetwork.BlockchainID
	if minimum := chain.SweepMinimums()[networkID]; minimum != "0.0015" {
		t.Fatalf("BITCOIN_SWEEP_MINIMUM_SAT=150000 shows as %q, want 0.0015", minimum)
	}
	keys := func() []string { return chain.PublicAssetCapabilities()[0].SweepAssetKeys() }
	if got := keys(); len(got) != 1 || got[0] != "native" {
		t.Fatalf("the composed lane advertises %v, want its native", got)
	}

	testutil.MustExec(t, db, `
		INSERT INTO chain_sweep_switches (blockchain_id, enabled, changed_by, change_reason)
		VALUES (?, false, 'operator:test', 'fee spike')`, networkID)
	if err := chain.sweepWorker.OpenSweep(ctx, chain.sweepNetwork, chain.cfg.Sweep); err != nil {
		t.Fatalf("the scheduled open while off: %v", err)
	}
	if got := keys(); len(got) != 0 {
		t.Fatalf("a network turned off still advertises %v", got)
	}

	opener := chain.SweepSessionOpeners()[networkID]
	if opener == nil {
		t.Fatal("the composed lane offers no Sweep now")
	}
	if err := opener.QueueSessionsNow(ctx, uuid.New()); !errors.Is(err, bitcoinoutbound.ErrInvalidWorker) {
		t.Fatalf("Sweep now for another network: %v, want %v", err, bitcoinoutbound.ErrInvalidWorker)
	}
	// Nothing to gather yet: the press is no error, and the switch is not what stops it.
	if err := opener.QueueSessionsNow(ctx, networkID); err != nil {
		t.Fatalf("Sweep now while off: %v", err)
	}
}
