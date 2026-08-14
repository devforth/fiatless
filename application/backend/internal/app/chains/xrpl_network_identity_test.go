package chains

import (
	"context"
	"errors"
	"strconv"
	"testing"

	chainxrpl "fiatless/internal/chainsync/xrpl"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/config"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// TestXRPLProvisionRefusesANodeOnAnotherNetwork proves the composition root
// actually reaches the runtime's network check (R0).
//
// The check itself was already tested inside
// internal/chainsync/xrpl/runtime. What nothing proved is that the CHAINS
// layer reaches it — a composition that provisioned before verifying, or that
// logged the refusal and carried on, would leave that runtime test green while
// the deployment ingested the wrong network.
//
// XRPL is where this costs most. Mainnet's ledger history below index 32570 was
// lost, so there is no genesis ledger to compare; server_info's network_id is
// the only signal; and an omitted network_id decodes to 0, which is Mainnet's
// own id. A mainnet-configured deployment pointed at Testnet would write a
// mainnet CAIP-2 identity — immutable once written — ingest testnet ledgers
// into it, and credit worthless testnet XRP as real deposits, with no error
// anywhere.
func TestXRPLProvisionRefusesANodeOnAnotherNetwork(t *testing.T) {
	mainnetID, err := strconv.ParseUint(xrplruntime.MainnetReference, 10, 32)
	if err != nil {
		t.Fatalf("parse the XRPL mainnet reference: %v", err)
	}

	// A node on another network, and a node too old to say. Both are answers a
	// real deployment can receive from a copy-pasted URL or a provider endpoint
	// that changed underneath it.
	for _, node := range []struct {
		name string
		info map[string]any
		want error
	}{
		{
			name: "another network",
			info: map[string]any{"build_version": "2.2.0", "network_id": mainnetID},
			want: xrplruntime.ErrNetworkMismatch,
		},
		{
			// rippled older than 1.11 omits the field. Silence must be refused,
			// not defaulted: an absent int decodes to 0, and 0 is Mainnet.
			name: "no network_id at all",
			info: map[string]any{"build_version": "1.9.4"},
			want: chainxrpl.ErrNetworkIDUnavailable,
		},
	} {
		t.Run(node.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)

			chain := &xrplChain{}
			loadXRPLChain(t, chain, db, xrplTestNodeReporting(t, node.info), nil, config.ModeTestnet)

			err := chain.Provision(context.Background())
			if err == nil {
				t.Fatal("XRPL provisioned against a node that does not serve its " +
					"network, so testnet ledgers would be ingested under a mainnet " +
					"identity that can never be corrected")
			}
			if !errors.Is(err, node.want) {
				t.Fatalf("provision returned %v, want %v", err, node.want)
			}
			// Refused BEFORE anything durable. The CAIP-2 identity row is
			// immutable, so a refusal that still wrote one would leave the
			// deployment permanently unable to provision correctly against the
			// right node.
			requireNoProvisionResidue(
				t, db, "chain_runtime_identities", "chain_sync_checkpoints")
		})
	}
}

// requireNoProvisionResidue proves the refusal wrote nothing a correct restart
// would then collide with.
//
// The tables are a parameter because the two families order their Provision
// differently, and only one of them promises this. XRPL verifies the node
// BEFORE provisioning.Seed and says so; Bitcoin seeds first and verifies its
// genesis afterwards, so a refused Bitcoin start leaves its identity row
// behind. That row is derived from the runtime's OWN configured network rather
// than from the node's answer, so it is correct rather than wrong, and a later
// start against the right node reuses it — which is why this is recorded here
// as a difference and not filed as a defect.
func requireNoProvisionResidue(t *testing.T, db *gorm.DB, tables ...string) {
	t.Helper()
	for _, table := range tables {
		var rows int64
		if err := db.Raw(`SELECT count(*) FROM ` + table).Scan(&rows).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if rows != 0 {
			t.Fatalf("the refused XRPL provision left %d rows in %s", rows, table)
		}
	}
}
