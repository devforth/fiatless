package chains

import (
	"context"
	"testing"

	bitcoinruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestBitcoinProvisionPublishesOnlyTheComposedLanes(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
	chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, map[string]string{
		"BITCOIN_OUTBOUND_ENABLED": "true",
	})

	if err := chain.Provision(context.Background()); err != nil {
		t.Fatalf("provision testnet Bitcoin: %v", err)
	}
	if chain.ingester == nil || chain.withdrawalWorker == nil {
		t.Fatalf("Provision composed ingester=%v withdrawal=%v",
			chain.ingester != nil, chain.withdrawalWorker != nil)
	}

	capabilities := chain.PublicAssetCapabilities()
	if len(capabilities) != 1 ||
		capabilities[0].Standard != models.AssetStandardNative {
		t.Fatalf("Bitcoin capabilities = %#v, want exactly the native asset", capabilities)
	}
	native := capabilities[0]
	if !native.DepositEnabled || !native.WithdrawalEnabled {
		t.Fatalf("a composed Bitcoin runtime published %#v", native)
	}
	// OPS-1: consolidation composes with no setting; the network's Auto sweep row is its only off.
	if chain.sweepWorker == nil || !native.SweepEnabled {
		t.Fatalf("Bitcoin composed consolidation=%t and advertised %t, want both", chain.sweepWorker != nil,
			native.SweepEnabled)
	}
}
