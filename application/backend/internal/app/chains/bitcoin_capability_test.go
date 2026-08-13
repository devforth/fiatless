package chains

import (
	"context"
	"strings"
	"testing"

	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/config"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// TestBitcoinProvisionPublishesOnlyTheComposedLanes is Bitcoin's real-Provision
// capability proof: envconfig, Init with a real wallet manager, Provision
// against a real database and a real node, and then the capability the public
// router would actually read.
//
// The positive half is the one that fails silently. Bitcoin has no legacy
// ingestion path at all, so a chain that provisions but publishes nothing takes
// no deposits and logs nothing about it — the outage looks exactly like a quiet
// day. The negative half is the reverse: a withdrawal or consolidation
// capability published without the UTXO ingester promises lanes that spend a
// coin set nothing fills, and every request then reports insufficient funds,
// which reads exactly like an empty wallet.
func TestBitcoinProvisionPublishesOnlyTheComposedLanes(t *testing.T) {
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
	// Consolidation was never switched on, so it must not be advertised however
	// spendable the chain otherwise is.
	if native.SweepEnabled {
		t.Fatal("Bitcoin advertised consolidation with no composed lane")
	}
	// The pinned revision is the one canonical provisioning just seeded. Zero
	// here would close every money command on the network with no explanation.
	if native.AllowlistRevision != 1 {
		t.Fatalf("Bitcoin published allowlist revision %d, want the seeded 1",
			native.AllowlistRevision)
	}
	// And the number is the database's, not a constant: it must match the row
	// the loaders select.
	var seeded int64
	if err := db.Raw(`
		SELECT max(revision) FROM asset_allowlist_revisions
		 WHERE blockchain_id = ? AND activated_at <= CURRENT_TIMESTAMP
	`, native.NetworkID).Scan(&seeded).Error; err != nil {
		t.Fatalf("read the seeded revision: %v", err)
	}
	if native.AllowlistRevision != seeded {
		t.Fatalf("published revision %d, database has %d", native.AllowlistRevision, seeded)
	}
}

// TestBitcoinWithoutACanonicalRuntimeIsRefusedAndPublishesNothing is the
// negative composition half, through the same real sequence: one environment
// variable changes and nothing may be advertised, because nothing was composed.
//
// The refusal is the newer half. Canonical ingestion is now the only ingestion
// path, so a chain configured without it would record no deposit at all — and
// publishing nothing is not a sufficient answer to that, because an operator
// reading an empty capability list cannot tell it from a chain still starting.
func TestBitcoinWithoutACanonicalRuntimeIsRefusedAndPublishesNothing(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	node := newBitcoinNodeServer(t, bitcoinruntime.SignetReference)
	chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, node.URL, map[string]string{
		"BITCOIN_CANONICAL_ENABLED": "false",
	})

	err := chain.Provision(context.Background())
	if err == nil {
		t.Fatal("a testnet Bitcoin chain started with no ingestion path at all")
	}
	if !strings.Contains(err.Error(), "BITCOIN_CANONICAL_ENABLED") {
		t.Fatalf("refused with %q, which does not name the setting to change", err)
	}
	if capabilities := chain.PublicAssetCapabilities(); len(capabilities) != 0 {
		t.Fatalf("a chain with no canonical runtime advertised %#v", capabilities)
	}
}
